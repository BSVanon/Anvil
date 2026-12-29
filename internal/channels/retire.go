package channels

import (
	"errors"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// Terminal records retire (K3). A closed record whose node output is in the
// earnings pot (or conclusively refused, or that never had one: a return) and
// whose close confirmed at least channels.terminal_keep_blocks ago is deleted
// from disk and memory, so the store is bounded by channels.max_channels like
// every other count. A write-uncertain record is never deleted, and a record
// still owing its earnings insertion is kept until it is settled.

// isTerminal reports a record in a state that is finished for good.
func isTerminal(entry admissionRecord) bool {
	return entry.State == StateClosed || entry.State == StateRefunded
}

// retirable reports whether a terminal record has been kept long enough.
func (s *Service) retirable(entry admissionRecord, tip uint32) bool {
	keep := uint64(s.config.TerminalKeepBlocks)
	switch entry.State {
	case StateClosed:
		if !entry.EarningsInserted && !entry.EarningsRefused {
			return false // still owes its earnings insertion
		}
		return entry.CloseConfirmedHeight != 0 && uint64(tip) >= uint64(entry.CloseConfirmedHeight)+keep
	case StateRefunded:
		return uint64(tip) >= uint64(entry.RefundLockTime)+keep
	}
	return false
}

// retireTerminal deletes every retirable terminal record at tip. Each
// candidate is re-read under its channel lock and skipped while write-uncertain.
// A delete that fails leaves the record in place for the next pass.
func (s *Service) retireTerminal(tip uint32) {
	for _, entry := range s.store.admissionSnapshot() {
		if !isTerminal(entry) {
			continue
		}
		if entry.State == StateClosed && entry.CloseConfirmedHeight == 0 {
			s.backfillCloseHeight(entry.ChannelID)
			if entry, _ = s.store.admissionEntry(entry.ChannelID); entry.CloseConfirmedHeight == 0 {
				continue
			}
		}
		if !s.retirable(entry, tip) {
			continue
		}
		lock := s.channelLock(entry.ChannelID)
		lock.Lock()
		if current, ok := s.store.admissionEntry(entry.ChannelID); ok && !s.store.IsUnavailable(entry.ChannelID) && s.retirable(current, tip) {
			if err := s.store.Delete(entry.ChannelID); err != nil {
				s.store.warn("terminal channel record not retired; retrying", "error_class", netguard.ErrorClass(err))
			}
		}
		lock.Unlock()
	}
}

// backfillCloseHeight stores the confirmation height of a closed record that
// does not carry one, read from its stored close proof.
func (s *Service) backfillCloseHeight(channelID string) {
	lock := s.channelLock(channelID)
	lock.Lock()
	defer lock.Unlock()
	if s.store.IsUnavailable(channelID) {
		return
	}
	_, _ = s.store.Update(channelID, func(next *Record) error {
		if next.State != StateClosed || next.CloseConfirmedHeight != 0 {
			return nil
		}
		tx, err := transaction.NewTransactionFromBEEF(next.CloseBEEF)
		if err != nil || tx.MerklePath == nil || tx.MerklePath.BlockHeight == 0 {
			return errors.New("closed record has no readable proof height")
		}
		next.CloseConfirmedHeight = tx.MerklePath.BlockHeight
		return nil
	})
}
