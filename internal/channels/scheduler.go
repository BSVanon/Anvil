package channels

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
)

// The close scheduler (CH2-B, draft §7.1): one goroutine per node that closes
// every channel with an accepted update when the tip reaches L − M, broadcasts
// the stored bytes once per new block until the node holds a merkle proof, and
// resumes from the stored records after a restart. The due index is rebuilt
// from the store's metadata at startup and at every pass, so it is bounded by
// channels.max_channels and no hook can be missed.

const (
	defaultSchedulerPoll = time.Minute
	closeAlarmBlocks     = 6
)

// TipFeed announces new header tips; the node's header store is one.
type TipFeed interface {
	SubscribeTip(ch chan uint32) func()
}

// EarningsSink takes a closed channel's node output into the earnings pot (CH2-C).
type EarningsSink interface {
	InternalizeClose(ctx context.Context, record *Record) error
}

type SchedulerOptions struct {
	Tips         TipFeed       // wakes a pass at each new tip; nil polls only
	PollInterval time.Duration // fallback pass interval, default one minute
	Logger       *slog.Logger
	Earnings     EarningsSink // nil leaves the close output for a later pass
}

// SchedulerHealth is the operator's view (doctor, /stats); it carries counts only.
type SchedulerHealth struct {
	Running             bool   `json:"running"`
	LastHeight          uint32 `json:"lastHeight"`
	Pending             int    `json:"pending"`             // accepted update, not yet due
	Overdue             int    `json:"overdue"`             // due reached, close not yet prepared
	Unconfirmed         int    `json:"unconfirmed"`         // close broadcast, proof not yet held
	NearLockUnconfirmed int    `json:"nearLockUnconfirmed"` // unconfirmed with fewer than 6 blocks to L
	EarningsPending     int    `json:"earningsPending"`     // closed, node output not yet in the pot
}

type Scheduler struct {
	service     *Service
	broadcaster Broadcaster
	tips        TipFeed
	interval    time.Duration
	logger      *slog.Logger
	earnings    EarningsSink

	mu      sync.Mutex
	health  SchedulerHealth
	alarms  map[string]uint32 // closing channel → tip last alarmed at; pruned every pass
	checked map[string]uint32 // open channel → tip last revisited at (CH2-C1); pruned every pass
	running bool
	passMu  sync.Mutex

	wake    chan struct{}
	stop    chan struct{}
	stopped chan struct{}
	once    sync.Once
}

func NewScheduler(service *Service, broadcaster Broadcaster, opts SchedulerOptions) *Scheduler {
	if opts.PollInterval <= 0 {
		opts.PollInterval = defaultSchedulerPoll
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	sch := &Scheduler{
		service: service, broadcaster: broadcaster, tips: opts.Tips, interval: opts.PollInterval, logger: opts.Logger, earnings: opts.Earnings,
		alarms: make(map[string]uint32), checked: make(map[string]uint32),
		wake: make(chan struct{}, 1), stop: make(chan struct{}), stopped: make(chan struct{}),
	}
	service.setScheduler(sch)
	return sch
}

// Start runs the scheduler until ctx ends or Stop is called.
func (sch *Scheduler) Start(ctx context.Context) {
	sch.mu.Lock()
	sch.running = true
	sch.mu.Unlock()
	go sch.run(ctx)
}

// Stop ends the goroutine and waits for it; a pass in flight finishes first.
func (sch *Scheduler) Stop() {
	sch.once.Do(func() { close(sch.stop) })
	sch.mu.Lock()
	running := sch.running
	sch.mu.Unlock()
	if running {
		<-sch.stopped
	}
}

// Wake asks for a pass now, for a close that should not wait for a block.
func (sch *Scheduler) Wake() {
	select {
	case sch.wake <- struct{}{}:
	default:
	}
}

func (sch *Scheduler) Health() SchedulerHealth {
	sch.mu.Lock()
	defer sch.mu.Unlock()
	health := sch.health
	health.Running = sch.running
	return health
}

// run learns of a new block from the tip feed (a buffered channel the header
// store sends every adopted tip to, without blocking) and otherwise passes
// every PollInterval, which also covers a feed-less node.
func (sch *Scheduler) run(ctx context.Context) {
	defer func() {
		sch.mu.Lock()
		sch.running = false
		sch.mu.Unlock()
		close(sch.stopped)
	}()
	tipCh := make(chan uint32, 1)
	if sch.tips != nil {
		defer sch.tips.SubscribeTip(tipCh)()
	}
	ticker := time.NewTicker(sch.interval)
	defer ticker.Stop()
	sch.Pass(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-sch.stop:
			return
		case <-tipCh:
		case <-sch.wake:
		case <-ticker.C:
		}
		sch.Pass(ctx)
	}
}

// Pass walks the metadata snapshot once at the current tip: due channels are
// prepared and settled, closing channels are settled, and the health counts
// are replaced. Passes never overlap.
func (sch *Scheduler) Pass(ctx context.Context) {
	sch.passMu.Lock()
	defer sch.passMu.Unlock()
	tip, err := sch.service.chain.CurrentHeight(ctx)
	if err != nil {
		sch.logger.Debug("channel scheduler could not read the tip", "error", err)
		return
	}
	health := SchedulerHealth{LastHeight: tip}
	due := sch.service.estimatedHeight(tip) // never the bare local tip: a frozen header sync still closes on time (K1)
	seen := make(map[string]struct{})
	for _, entry := range sch.service.store.admissionSnapshot() {
		switch {
		case openWithUpdate(entry):
			seen[entry.ChannelID] = struct{}{}
			entry = sch.revisit(ctx, entry, tip)
			if due < entry.CloseDueHeight {
				health.Pending++
				continue
			}
			// Due: the stored latest split goes out whether or not the deposit
			// re-credited (CH2-C1); an unspendable deposit fails the broadcast,
			// which is retried like any other.
			record, err := sch.service.prepareClose(ctx, entry.ChannelID, nil)
			if err != nil {
				health.Overdue++
				sch.logger.Warn("channel close could not be prepared; retrying", "channel", entry.ChannelID, "error", err)
				continue
			}
			sch.settle(ctx, record, tip, &health)
		case entry.State == StateClosing || (entry.State == StateClosed && !entry.EarningsInserted && !entry.EarningsRefused):
			record, ok := sch.service.store.Get(entry.ChannelID)
			if !ok || sch.service.store.IsUnavailable(entry.ChannelID) {
				continue
			}
			seen[entry.ChannelID] = struct{}{}
			sch.settle(ctx, record, tip, &health)
		}
	}
	sch.mu.Lock()
	for id := range sch.alarms {
		if _, ok := seen[id]; !ok {
			delete(sch.alarms, id)
		}
	}
	for id := range sch.checked {
		if _, ok := seen[id]; !ok {
			delete(sch.checked, id)
		}
	}
	sch.health = health
	sch.mu.Unlock()
}

// CloseNow runs the close path on a close prepared outside a pass (the payer's
// cooperative close, CH2-D; the operator's close, CH2-F), so its first
// broadcast precedes the answer. It never overlaps a pass; the health counts
// are left to the next pass. It returns the record as stored afterwards.
func (sch *Scheduler) CloseNow(ctx context.Context, record *Record) *Record {
	sch.passMu.Lock()
	defer sch.passMu.Unlock()
	tip, err := sch.service.chain.CurrentHeight(ctx)
	if err != nil {
		sch.logger.Debug("channel scheduler could not read the tip", "error", err)
		return record
	}
	var scratch SchedulerHealth
	sch.settle(ctx, record, tip, &scratch)
	if stored, ok := sch.service.store.Get(record.ChannelID); ok {
		return stored
	}
	return record
}

// settle moves one closing record along: the proof is checked first, then
// the stored bytes go out once per new block, and under 6 blocks to L an
// unconfirmed close alarms once per block. A closed record's node output is
// handed to the earnings sink until it is in the pot.
func (sch *Scheduler) settle(ctx context.Context, record *Record, tip uint32, health *SchedulerHealth) {
	if record.State == StateClosing {
		closed, err := sch.service.confirmClose(ctx, record)
		if err != nil {
			sch.logger.Debug("channel close proof not yet available", "channel", record.ChannelID, "error", err)
		}
		if closed {
			record, _ = sch.service.store.Get(record.ChannelID)
		} else {
			if record.CloseBroadcastHeight < tip {
				if err := sch.service.broadcastClose(record, tip, sch.broadcaster); err != nil {
					sch.logger.Warn("channel close broadcast failed; retrying next block", "channel", record.ChannelID, "error", err)
				}
			}
			health.Unconfirmed++
			if tip+closeAlarmBlocks > record.RefundLockTime {
				health.NearLockUnconfirmed++
				sch.alarm(record, tip)
			}
			return
		}
	}
	if record != nil && record.State == StateClosed && !record.EarningsInserted && !record.EarningsRefused && !sch.insertEarnings(ctx, record) {
		health.EarningsPending++
	}
}

func (sch *Scheduler) alarm(record *Record, tip uint32) {
	sch.mu.Lock()
	last, alarmed := sch.alarms[record.ChannelID]
	sch.alarms[record.ChannelID] = tip
	sch.mu.Unlock()
	if alarmed && last == tip {
		return
	}
	sch.logger.Warn("channel close is unconfirmed with fewer than 6 blocks to its refund lock",
		"channel", record.ChannelID, "tip", tip, "lock", record.RefundLockTime)
}

// insertEarnings hands a closed channel's node output to the earnings sink
// once; the flag is set only after the sink has it (CH2-C). It reports
// whether the output is in the pot with the flag stored. A conclusive refusal
// by the earnings wallet is marked on the record and not retried (CH2-C3); a
// transient error is retried at the next pass.
func (sch *Scheduler) insertEarnings(ctx context.Context, record *Record) bool {
	if sch.earnings == nil {
		// Without a pot, only a return (no node output, CH2-E) is settled.
		if paysNode, err := closePaysNode(record); err != nil || paysNode {
			return false
		}
	} else if err := sch.earnings.InternalizeClose(ctx, record); err != nil {
		if errors.Is(err, anvilwallet.ErrBasketOutputRefused) {
			sch.markEarningsRefused(record)
			return false
		}
		sch.logger.Warn("channel close output not yet in earnings; retrying", "channel", record.ChannelID, "error", err)
		return false
	}
	if _, err := sch.service.store.Update(record.ChannelID, func(next *Record) error {
		next.EarningsInserted = true
		return nil
	}); err != nil {
		sch.logger.Warn("channel earnings flag not stored; a restart reconciles it", "channel", record.ChannelID, "error", err)
		return false
	}
	return true
}

// markEarningsRefused stores the durable refused mark and warns once; the
// marked record is skipped by every later pass. If the mark cannot be stored
// the next pass tries the insertion again and warns again.
func (sch *Scheduler) markEarningsRefused(record *Record) {
	if _, err := sch.service.store.Update(record.ChannelID, func(next *Record) error {
		next.EarningsRefused = true
		return nil
	}); err != nil {
		sch.logger.Warn("channel earnings refused mark not stored; retrying", "channel", record.ChannelID, "error", err)
		return
	}
	sch.logger.Warn("the earnings wallet refused the channel close output; not retried, see doctor channels.earnings_refused", "channel", record.ChannelID)
}
