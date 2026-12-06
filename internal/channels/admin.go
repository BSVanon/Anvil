package channels

import (
	"context"
	"errors"
	"sort"
)

// CH2-F: the operator's view and actions. Every read here is metadata only:
// no BEEF, no key, no signature leaves the store through it. The payer's
// identity key is the one identity it names, and the admin routes serve it
// to the operator alone.

const (
	defaultListLimit = 100
	maxListLimit     = 500
)

// ValidChannelID reports whether id has the wire shape: 64 lowercase hex characters.
func ValidChannelID(id string) bool {
	if len(id) != 64 {
		return false
	}
	_, err := decodeLowerHex(id)
	return err == nil
}

// Summary is one channel as the operator sees it.
type Summary struct {
	ChannelID        string `json:"channelId"`
	PayerIdentityKey string `json:"payerIdentityKey"`
	State            string `json:"state"`
	OpenedAt         int64  `json:"openedAt"`
	DepositTxID      string `json:"depositTxid"`
	DepositVout      uint32 `json:"depositVout"`
	DepositValue     uint64 `json:"depositValue"`
	Fee              uint64 `json:"fee"`
	RefundLockTime   uint32 `json:"refundLockTime"`
	Confirmed        bool   `json:"confirmed"`
	LastSeq          uint64 `json:"lastSeq"`
	LastAmount       uint64 `json:"lastAmount"`
	CloseDueHeight   uint32 `json:"closeDueHeight"`
	CloseTxID        string `json:"closeTxid,omitempty"`
	// CloseBroadcastHeight is the estimated height at the last accepted
	// broadcast; it can be ahead of the real tip while the tip is frozen.
	CloseBroadcastHeight uint32 `json:"closeBroadcastHeight,omitempty"`
	ReturnMarked         bool   `json:"returnMarked"`
	EarningsInserted     bool   `json:"earningsInserted"`
	// EarningsRefused: the earnings wallet refused the close output for good;
	// not retried (CH2-C3).
	EarningsRefused bool `json:"earningsRefused"`
	// WriteUncertain: the record's last write may not have reached disk; it is
	// unavailable until a restart reconciles it (CH2-P1).
	WriteUncertain bool `json:"writeUncertain"`
}

func (s *Service) summarize(record *Record) Summary {
	return Summary{
		ChannelID: record.ChannelID, PayerIdentityKey: record.PayerIdentityKey, State: record.State, OpenedAt: record.OpenedAt,
		DepositTxID: record.DepositTxID, DepositVout: record.DepositVout, DepositValue: record.DepositValue, Fee: record.Fee,
		RefundLockTime: record.RefundLockTime, Confirmed: record.Confirmed, LastSeq: record.LastSequence, LastAmount: record.LastAmount,
		CloseDueHeight: record.CloseDueHeight, CloseTxID: record.CloseTxID, CloseBroadcastHeight: record.CloseBroadcastHeight,
		ReturnMarked: record.ReturnMarked, EarningsInserted: record.EarningsInserted, EarningsRefused: record.EarningsRefused,
		WriteUncertain: s.store.IsUnavailable(record.ChannelID),
	}
}

// List returns the channels after afterID in channelId order, at most limit
// (default 100, cap 500), the id to continue from when more follow, and the
// node-wide total. It reads the stripped snapshot, never a BEEF.
func (s *Service) List(afterID string, limit int) ([]Summary, string, int) {
	if limit <= 0 {
		limit = defaultListLimit
	}
	if limit > maxListLimit {
		limit = maxListLimit
	}
	records := s.store.Snapshot()
	sort.Slice(records, func(i, j int) bool { return records[i].ChannelID < records[j].ChannelID })
	page := make([]Summary, 0, limit)
	next := ""
	for _, record := range records {
		if record.ChannelID <= afterID {
			continue
		}
		if len(page) == limit {
			next = page[len(page)-1].ChannelID
			break
		}
		page = append(page, s.summarize(record))
	}
	return page, next, len(records)
}

// Describe is List for one channel.
func (s *Service) Describe(channelID string) (*Summary, error) {
	record, ok := s.store.Get(channelID)
	if !ok {
		return nil, coded(CodeUnknownChannel, errors.New("channel not found"))
	}
	summary := s.summarize(record)
	return &summary, nil
}

// OperatorClose closes a channel at its latest accepted split now, through
// the scheduler path (CH2-B), so the first broadcast precedes the answer. A
// channel with no update is nothing-to-close; a closing or closed one is
// returned as stored without another broadcast.
func (s *Service) OperatorClose(ctx context.Context, channelID string) (*Record, error) {
	lock := s.channelLock(channelID)
	lock.Lock()
	record, ok := s.store.Get(channelID)
	wasOpen := ok && record.State != StateClosing && record.State != StateClosed
	record, err := s.prepareCloseLocked(ctx, channelID, nil)
	lock.Unlock()
	if err != nil {
		return nil, err
	}
	if wasOpen {
		record = s.settleNow(ctx, record)
	}
	return record, nil
}

// DoctorCounts is the doctor's view (CH2-F): whether the scheduler runs and
// how many channels need the operator's eye, each a count.
type DoctorCounts struct {
	SchedulerRunning bool   `json:"schedulerRunning"`
	Tip              uint32 `json:"tip"`
	Channels         int    `json:"channels"`        // non-terminal channels
	Overdue          int    `json:"overdue"`         // past L − M with no close broadcast yet
	NearLock         int    `json:"nearLock"`        // close unconfirmed with fewer than 6 blocks to L
	WriteUncertain   int    `json:"writeUncertain"`  // record write uncertain until restart (CH2-P1)
	AwaitingRecheck  int    `json:"awaitingRecheck"` // kept proof awaiting the header chain (CH2-P5)
	// AwaitingWithUpdate: awaiting-confirmation records that carry an accepted
	// update; the scheduler closes them at L − M whether or not the deposit
	// re-credits (CH2-C1).
	AwaitingWithUpdate int `json:"awaitingWithUpdate"`
	// TipStale: the header tip is older than channels.stale_tip_minutes, so
	// paid updates are refused; TipAgeMinutes is its age (K1).
	// Terminal: closed and refunded records kept until channels.terminal_keep_blocks
	// after their close confirmed (K3).
	Terminal      int  `json:"terminal"`
	TipStale      bool `json:"tipStale"`
	TipAgeMinutes int  `json:"tipAgeMinutes"`
	// EarningsRefused: closed channels whose node output the earnings wallet
	// refused for good; the scheduler does not retry them (CH2-C3).
	EarningsRefused int `json:"earningsRefused"`
}

// SchedulerHealth reports the installed scheduler's counts, and whether one is installed.
func (s *Service) SchedulerHealth() (SchedulerHealth, bool) {
	s.schedulerMu.Lock()
	sch := s.scheduler
	s.schedulerMu.Unlock()
	if sch == nil {
		return SchedulerHealth{}, false
	}
	return sch.Health(), true
}

// DoctorCounts walks the metadata snapshot at the current tip (or the
// scheduler's last tip when the chain does not answer).
func (s *Service) DoctorCounts(ctx context.Context) DoctorCounts {
	health, _ := s.SchedulerHealth()
	counts := DoctorCounts{SchedulerRunning: health.Running, Tip: health.LastHeight}
	if tip, err := s.chain.CurrentHeight(ctx); err == nil {
		counts.Tip = tip
	}
	counts.TipStale, counts.TipAgeMinutes = s.TipStale()
	due := s.estimatedHeight(counts.Tip)
	for _, entry := range s.store.admissionSnapshot() {
		if s.store.IsUnavailable(entry.ChannelID) {
			counts.WriteUncertain++
		}
		switch entry.State {
		case StateClosed:
			counts.Terminal++
			if entry.EarningsRefused {
				counts.EarningsRefused++
			}
			continue
		case StateAwaitingConfirmation:
			if entry.KeptProof {
				counts.AwaitingRecheck++
			}
			if entry.LastSequence != 0 {
				counts.AwaitingWithUpdate++
				if !entry.ReturnMarked && due >= entry.CloseDueHeight {
					counts.Overdue++
				}
			}
		case StateActive:
			if entry.LastSequence != 0 && !entry.ReturnMarked && due >= entry.CloseDueHeight {
				counts.Overdue++
			}
		case StateRefunded:
			counts.Terminal++
			continue
		case StateClosing:
			record, ok := s.store.Get(entry.ChannelID)
			if !ok {
				continue
			}
			if record.CloseBroadcastHeight == 0 {
				counts.Overdue++
			}
			if counts.Tip+closeAlarmBlocks > record.RefundLockTime {
				counts.NearLock++
			}
		}
		counts.Channels++
	}
	return counts
}
