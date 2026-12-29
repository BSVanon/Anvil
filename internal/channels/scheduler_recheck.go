package channels

import (
	"context"

	"github.com/BSVanon/Anvil/internal/netguard"
)

// The scheduler's per-tip chain work for open channels with an accepted update
// (CH2-C1, review F1). An awaiting-confirmation record with an update was
// active once (a reorg, a startup recheck or a status answer moved it) and
// the node's earnings are in its latest split: the pass offers it the
// re-credit (the kept proof against the node's headers first, then a fetch)
// and, due or not credited, the close goes out from the stored split, so the
// earnings never fall to the payer's refund at L.

// openWithUpdate reports whether entry is a channel the pass must keep
// closing for: active or awaiting-confirmation, with an accepted update, and
// not marked for return (a marked channel is left to the payer's refund).
func openWithUpdate(entry admissionRecord) bool {
	return entry.LastSequence != 0 && !entry.ReturnMarked &&
		(entry.State == StateActive || entry.State == StateAwaitingConfirmation)
}

// revisit runs the chain work for one open channel at most once per channel
// per tip: `checked` remembers the tip, in memory, and the pass prunes it to
// the channels it saw, so it is bounded like the due index. It returns the
// channel's metadata afterwards.
func (sch *Scheduler) revisit(ctx context.Context, entry admissionRecord, tip uint32) admissionRecord {
	sch.mu.Lock()
	last, done := sch.checked[entry.ChannelID]
	sch.checked[entry.ChannelID] = tip
	sch.mu.Unlock()
	if done && last == tip {
		return entry
	}
	switch entry.State {
	case StateAwaitingConfirmation:
		creditCtx, cancel := context.WithTimeout(ctx, sch.service.lookupDeadline)
		_, err := sch.service.creditAwaitingOffLock(creditCtx, entry.ChannelID)
		cancel()
		if err != nil {
			sch.logger.Debug("channel with an accepted update still awaits its deposit confirmation", "error_class", netguard.ErrorClass(err))
		}
	case StateActive:
		// The status source is asked here, not on the paid request (CH2-C2).
		deactivated, err := sch.service.recheckDepositStatus(ctx, entry.ChannelID)
		if err != nil {
			sch.logger.Debug("channel deposit status not rechecked", "error_class", netguard.ErrorClass(err))
		}
		if deactivated {
			sch.logger.Warn("channel deposit reported unmined by the status source; the channel awaits confirmation")
		}
	}
	if current, ok := sch.service.store.admissionEntry(entry.ChannelID); ok {
		return current
	}
	return entry
}

// recheckDepositStatus asks the status source about an active channel's
// deposit and, on a positive unmined answer (a reorg the headers have not yet
// shown, a stale block), moves it to awaiting-confirmation with the proof
// kept. A miss or an error changes nothing (CH2-P2). It reports whether the
// stored record was deactivated. The status call runs with no channel lock
// held (CH2-R2-1), so a paid request on the channel never waits for the
// status source; the answer is applied only if the channel is still active at
// the sequence it was read at, and a changed channel is left to the next tip.
func (s *Service) recheckDepositStatus(ctx context.Context, channelID string) (bool, error) {
	lock := s.channelLock(channelID)
	lock.Lock()
	record, ok := s.store.Get(channelID)
	unavailable := s.store.IsUnavailable(channelID)
	lock.Unlock()
	if !ok || record.State != StateActive || unavailable {
		return false, nil
	}
	callCtx, cancel := context.WithTimeout(ctx, s.lookupDeadline)
	defer cancel()
	status, err := s.txStatus(callCtx, record.DepositTxID)
	if err != nil || status == nil || !status.Found || status.Mined {
		return false, err
	}
	lock.Lock()
	defer lock.Unlock()
	current, ok := s.store.admissionEntry(channelID)
	if !ok || current.State != StateActive || current.LastSequence != record.LastSequence || s.store.IsUnavailable(channelID) {
		return false, nil
	}
	if err := s.deactivate(channelID, record); err != nil {
		return false, err
	}
	return true, nil
}
