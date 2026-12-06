package channels

import (
	"context"
	"errors"
)

// verifyDepositOverNetwork asks the status source and the proof fetcher about
// record's deposit and checks what comes back against the node's own header
// chain. It writes nothing and holds no lock of its own; the caller decides
// what to do with the proof. The record is awaiting confirmation here, so a
// refusal needs no deactivation. Errors are the coded answers a credit gives.
func (s *Service) verifyDepositOverNetwork(ctx context.Context, record *Record) ([]byte, error) {
	status, err := s.txStatus(ctx, record.DepositTxID)
	if err != nil || status == nil || !status.Found || !status.Mined {
		return nil, coded(CodeNotCredited, errors.New("deposit is not confirmed"))
	}
	tip, err := s.chain.CurrentHeight(ctx)
	if err != nil || tip < status.BlockHeight || tip-status.BlockHeight+1 < 1 {
		return nil, coded(CodeNotCredited, errors.New("deposit lacks confirmations on the node header chain"))
	}
	proofBEEF, _, err := s.fetchBEEFBounded(ctx, record.DepositTxID)
	if err != nil {
		return nil, coded(CodeNotCredited, errors.New("deposit proof is unavailable"))
	}
	if err := s.checkBEEFSize(proofBEEF); err != nil {
		return nil, coded(CodeNotCredited, errors.New("deposit proof exceeds the configured limit"))
	}
	tx, err := parseAtomicBEEF(ctx, proofBEEF, s.chain)
	if err != nil || tx.TxID().String() != record.DepositTxID {
		return nil, coded(CodeNotCredited, errors.New("deposit proof does not verify"))
	}
	if err := validateDeposit(tx, record, false); err != nil {
		return nil, coded(CodeNotCredited, err)
	}
	if depth, err := confirmedDepth(ctx, tx, s.chain); err != nil || depth < 1 {
		return nil, coded(CodeNotCredited, errors.New("deposit proof is not confirmed"))
	}
	if s.beforeCreditCommit != nil {
		s.beforeCreditCommit()
	}
	valid, err := s.recheckProof(ctx, tx)
	if err != nil {
		return nil, coded(CodeUnavailable, err)
	}
	if !valid {
		return nil, coded(CodeNotCredited, errors.New("deposit proof left the node header chain"))
	}
	return proofBEEF, nil
}

var errCreditSuperseded = errors.New("channel changed while its deposit was checked")

// creditAwaitingOffLock is Credit for the scheduler's revisit of an awaiting
// channel (MF-CH2): the status and proof calls run with no channel lock held,
// so a paid request on the channel never waits behind them, as for the status
// recheck (CH2-R2-1). The answer is applied by re-reading the record under the
// lock; a channel that is no longer awaiting is left as it is.
func (s *Service) creditAwaitingOffLock(ctx context.Context, channelID string) (*Record, error) {
	lock := s.channelLock(channelID)
	lock.Lock()
	record, ok := s.store.Get(channelID)
	unavailable := s.store.IsUnavailable(channelID)
	lock.Unlock()
	if !ok || unavailable || record.State != StateAwaitingConfirmation || len(record.DepositBEEF) == 0 ||
		(len(record.ConfirmationBEEF) != 0 && keptProofVerifies(ctx, record, s.chain)) {
		// Nothing to fetch: the locked path answers from the record alone.
		return s.Credit(ctx, channelID)
	}
	proofBEEF, err := s.verifyDepositOverNetwork(ctx, record)
	if err != nil {
		return record, err
	}
	lock.Lock()
	defer lock.Unlock()
	next, err := s.store.Update(channelID, func(next *Record) error {
		if next.State != StateAwaitingConfirmation {
			return errCreditSuperseded
		}
		next.State = StateActive
		next.ConfirmationBEEF = append([]byte(nil), proofBEEF...)
		next.Confirmed = true
		return nil
	})
	if errors.Is(err, errCreditSuperseded) {
		current, _ := s.store.Get(channelID)
		return current, nil
	}
	return next, err
}
