package channels

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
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

// Pass walks the metadata snapshot once at the current tip in two phases
// (K2). Phase one broadcasts: every due close is prepared and sent from its
// stored bytes, and every stored close never yet broadcast is sent, before
// any proof or status lookup. Phase two does the lookups, each bounded by the
// lookup deadline: confirmation of closes broadcast in an earlier pass, the
// once-per-tip status rechecks of open channels, and the earnings insertions.
// The health counts are replaced. Passes never overlap.
func (sch *Scheduler) Pass(ctx context.Context) {
	sch.passMu.Lock()
	defer sch.passMu.Unlock()
	tip, err := sch.service.chain.CurrentHeight(ctx)
	if err != nil {
		sch.logger.Debug("channel scheduler could not read the tip", "error_class", netguard.ErrorClass(err))
		return
	}
	health := SchedulerHealth{LastHeight: tip}
	due := sch.service.estimatedHeight(tip) // never the bare local tip: a frozen header sync still closes on time (K1)
	seen := make(map[string]struct{})
	sent := make(map[string]struct{}) // closes whose first broadcast was tried in this pass
	snapshot := sch.service.store.admissionSnapshot()
	for _, entry := range snapshot {
		switch {
		case openWithUpdate(entry) && due >= entry.CloseDueHeight:
			seen[entry.ChannelID] = struct{}{}
			// Due: the stored latest split goes out whether or not the deposit
			// re-credited (CH2-C1); an unspendable deposit fails the broadcast,
			// which is retried like any other.
			record, err := sch.service.prepareClose(ctx, entry.ChannelID, nil)
			if err != nil {
				health.Overdue++
				sch.logger.Warn("channel close could not be prepared; retrying", "error_class", netguard.ErrorClass(err))
				continue
			}
			sch.sendFirst(record, tip, sent)
		case entry.State == StateClosing:
			if record, ok := sch.service.store.Get(entry.ChannelID); ok && !sch.service.store.IsUnavailable(entry.ChannelID) {
				sch.sendFirst(record, tip, sent)
			}
		}
	}
	for _, entry := range snapshot {
		switch {
		case openWithUpdate(entry):
			seen[entry.ChannelID] = struct{}{}
			if due >= entry.CloseDueHeight {
				// Prepared in phase one, or still active when that failed.
				if current, ok := sch.service.store.Get(entry.ChannelID); ok && current.State == StateClosing {
					sch.settle(ctx, current, tip, &health, sent)
				}
				continue
			}
			sch.revisit(ctx, entry, tip)
			health.Pending++
		case entry.State == StateClosing || (entry.State == StateClosed && !entry.EarningsInserted && !entry.EarningsRefused):
			record, ok := sch.service.store.Get(entry.ChannelID)
			if !ok || sch.service.store.IsUnavailable(entry.ChannelID) {
				continue
			}
			seen[entry.ChannelID] = struct{}{}
			sch.settle(ctx, record, tip, &health, sent)
		}
	}
	sch.service.retireTerminal(tip)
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

// sendFirst broadcasts a stored close that has never been broadcast, and
// marks it as sent in this pass so no lookup precedes or follows it here.
func (sch *Scheduler) sendFirst(record *Record, tip uint32, sent map[string]struct{}) {
	if record.State != StateClosing || record.CloseBroadcastHeight != 0 {
		return
	}
	sent[record.ChannelID] = struct{}{}
	// The broadcast height is the estimate, so the once-per-block resend in settle compares like with like.
	if err := sch.service.broadcastClose(record, sch.service.estimatedHeight(tip), sch.broadcaster); err != nil {
		sch.logger.Warn("channel close broadcast failed; retrying", "error_class", netguard.ErrorClass(err))
	}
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
		sch.logger.Debug("channel scheduler could not read the tip", "error_class", netguard.ErrorClass(err))
		return record
	}
	var scratch SchedulerHealth
	sent := make(map[string]struct{})
	sch.sendFirst(record, tip, sent)
	sch.settle(ctx, record, tip, &scratch, sent)
	if stored, ok := sch.service.store.Get(record.ChannelID); ok {
		return stored
	}
	return record
}

// settle moves one closing record along: a close broadcast in an earlier pass
// has its proof looked up first (bounded), then the stored bytes go out once
// per new block, and under 6 blocks to L an unconfirmed close alarms once per
// block. A close first sent in this pass (sent) is not looked up or sent
// again. A closed record's node output is handed to the earnings sink until
// it is in the pot.
func (sch *Scheduler) settle(ctx context.Context, record *Record, tip uint32, health *SchedulerHealth, sent map[string]struct{}) {
	if record.State == StateClosing {
		// The same estimate as the due check (K1): a frozen header tip must not
		// hold back the resend or the overdue alarm (MF-CH1).
		est := sch.service.estimatedHeight(tip)
		_, justSent := sent[record.ChannelID]
		closed := false
		if !justSent {
			var err error
			if closed, err = sch.service.confirmClose(ctx, record); err != nil {
				sch.logger.Debug("channel close proof not yet available", "error_class", netguard.ErrorClass(err))
			}
		}
		if closed {
			record, _ = sch.service.store.Get(record.ChannelID)
		} else {
			if !justSent && record.CloseBroadcastHeight < est {
				if err := sch.service.broadcastClose(record, est, sch.broadcaster); err != nil {
					sch.logger.Warn("channel close broadcast failed; retrying next block", "error_class", netguard.ErrorClass(err))
				}
			}
			health.Unconfirmed++
			if est+closeAlarmBlocks > record.RefundLockTime {
				health.NearLockUnconfirmed++
				sch.alarm(record, est)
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
		"tip", tip, "lock", record.RefundLockTime)
}
