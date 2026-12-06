package channels

import "context"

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
	if entry.State == StateAwaitingConfirmation {
		if _, err := sch.service.Credit(ctx, entry.ChannelID); err != nil {
			sch.logger.Debug("channel with an accepted update still awaits its deposit confirmation", "channel", entry.ChannelID, "error", err)
		}
	}
	if current, ok := sch.service.store.admissionEntry(entry.ChannelID); ok {
		return current
	}
	return entry
}
