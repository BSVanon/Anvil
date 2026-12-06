package channels

import (
	"context"
	"errors"

	"github.com/BSVanon/Anvil/internal/spv"
)

func (s *Service) Credit(ctx context.Context, channelID string) (*Record, error) {
	lock := s.channelLock(channelID)
	lock.Lock()
	defer lock.Unlock()
	return s.creditLocked(ctx, channelID)
}

func (s *Service) creditLocked(ctx context.Context, channelID string) (*Record, error) {
	return s.creditLockedMode(ctx, channelID, true)
}

// creditLockedMode is creditLocked; with network false it never calls the
// status source or the proof fetcher (CH2-R2-2): an awaiting channel is
// re-credited from its kept proof alone, and anything else is not credited.
func (s *Service) creditLockedMode(ctx context.Context, channelID string, network bool) (*Record, error) {
	record, ok := s.store.Get(channelID)
	if !ok {
		return nil, coded(CodeUnknownChannel, errors.New("channel not found"))
	}
	if s.store.IsUnavailable(channelID) {
		return record, coded(CodeUnavailable, errors.New("channel durability is uncertain until restart"))
	}
	if len(record.DepositBEEF) == 0 || record.State == StateOpened {
		return record, coded(CodeNotCredited, errors.New("deposit has not been funded"))
	}
	if record.State == StateClosing || record.State == StateClosed || record.State == StateRefunded {
		return record, coded(CodeClosed, errors.New("channel is closed"))
	}
	if record.State == StateActive {
		return s.recreditActive(ctx, channelID, record)
	}
	if len(record.ConfirmationBEEF) != 0 && keptProofVerifies(ctx, record, s.chain) {
		// A proof kept through a startup recheck (CH2-P5) verifies again: no fetch needed.
		return s.store.Update(channelID, func(next *Record) error {
			next.State = StateActive
			next.Confirmed = true
			return nil
		})
	}
	if !network {
		return record, coded(CodeNotCredited, errors.New("deposit is not confirmed"))
	}
	status, err := s.txStatus(ctx, record.DepositTxID)
	if err != nil || status == nil || !status.Found || !status.Mined {
		return s.notCreditedAfterDeactivate(channelID, record, "deposit is not confirmed")
	}
	tip, err := s.chain.CurrentHeight(ctx)
	if err != nil || tip < status.BlockHeight || tip-status.BlockHeight+1 < 1 {
		return s.notCreditedAfterDeactivate(channelID, record, "deposit lacks confirmations on the node header chain")
	}
	proofBEEF, _, err := s.fetchBEEFBounded(ctx, record.DepositTxID)
	if err != nil {
		return s.notCreditedAfterDeactivate(channelID, record, "deposit proof is unavailable")
	}
	if err := s.checkBEEFSize(proofBEEF); err != nil {
		return s.notCreditedAfterDeactivate(channelID, record, "deposit proof exceeds the configured limit")
	}
	tx, err := parseAtomicBEEF(ctx, proofBEEF, s.chain)
	if err != nil || tx.TxID().String() != record.DepositTxID {
		return s.notCreditedAfterDeactivate(channelID, record, "deposit proof does not verify")
	}
	if err := validateDeposit(tx, record, false); err != nil {
		if deactivateErr := s.deactivate(channelID, record); deactivateErr != nil {
			return record, coded(CodeUnavailable, deactivateErr)
		}
		return record, coded(CodeNotCredited, err)
	}
	if depth, err := confirmedDepth(ctx, tx, s.chain); err != nil || depth < 1 {
		return s.notCreditedAfterDeactivate(channelID, record, "deposit proof is not confirmed")
	}
	if s.beforeCreditCommit != nil {
		s.beforeCreditCommit()
	}
	valid, err := s.recheckProof(ctx, tx)
	if err != nil {
		return record, coded(CodeUnavailable, err)
	}
	if !valid {
		return s.notCreditedAfterDeactivate(channelID, record, "deposit proof left the node header chain")
	}
	return s.store.Update(channelID, func(next *Record) error {
		next.State = StateActive
		next.ConfirmationBEEF = append([]byte(nil), proofBEEF...)
		next.Confirmed = true
		return nil
	})
}

// recreditActive answers for a credited channel from the node's own header
// chain alone (CH2-P2, CH2-C2): the stored proof is the evidence, and only a
// definite reorg, the proof's root leaving the header chain, moves the channel
// back to awaiting-confirmation here. No network call runs on a paid request;
// the status source is asked by the scheduler pass, once per channel per new
// tip (recheckDepositStatus).
func (s *Service) recreditActive(ctx context.Context, channelID string, record *Record) (*Record, error) {
	valid, err := s.recheckRecordProof(ctx, record)
	if err != nil {
		return record, coded(CodeUnavailable, err)
	}
	if !valid {
		return s.notCreditedAfterDeactivate(channelID, record, "deposit proof left the node header chain")
	}
	return record, nil
}

func (s *Service) notCreditedAfterDeactivate(channelID string, record *Record, reason string) (*Record, error) {
	if err := s.deactivate(channelID, record); err != nil {
		return record, coded(CodeUnavailable, err)
	}
	return record, coded(CodeNotCredited, errors.New(reason))
}

// deactivate moves an active channel back to awaiting-confirmation with its
// proof kept (CH2-P5, CH2-C1): the kept proof re-credits the channel without
// a fetch once the headers hold it again, and the doctor's recheck row counts
// the record meanwhile. The record's accepted update stays, and the scheduler
// closes from it at L − M whether or not the credit returns.
func (s *Service) deactivate(channelID string, record *Record) error {
	if record == nil || record.State != StateActive {
		return nil
	}
	_, err := s.store.Update(channelID, func(next *Record) error {
		if next.State == StateActive {
			next.State = StateAwaitingConfirmation
		}
		return nil
	})
	return err
}

func (s *Service) txStatus(ctx context.Context, txid string) (*spv.TxStatusResult, error) {
	if contextual, ok := s.proofs.(ContextualProofSource); ok {
		return contextual.TxStatusContext(ctx, txid)
	}
	return s.proofs.TxStatus(txid)
}
