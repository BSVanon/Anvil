package channels

import (
	"context"
	"errors"

	"github.com/BSVanon/Anvil/internal/netguard"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
)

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
		sch.logger.Warn("channel close output not yet in earnings; retrying", "error_class", netguard.ErrorClass(err))
		return false
	}
	if _, err := sch.service.store.Update(record.ChannelID, func(next *Record) error {
		next.EarningsInserted = true
		return nil
	}); err != nil {
		sch.logger.Warn("channel earnings flag not stored; a restart reconciles it", "error_class", netguard.ErrorClass(err))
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
		sch.logger.Warn("channel earnings refused mark not stored; retrying", "error_class", netguard.ErrorClass(err))
		return
	}
	sch.logger.Warn("the earnings wallet refused the channel close output; not retried, see doctor channels.earnings_refused", "code", "earnings_refused")
}
