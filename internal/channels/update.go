package channels

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
)

func (s *Service) AcceptUpdate(ctx context.Context, update Update) (*Record, error) {
	record, _, err := s.AcceptPaidUpdate(ctx, update)
	return record, err
}

// AcceptPaidUpdate records update as one compare-and-swap on (lastSeq,
// lastAmount) and returns the record and the debit, amount − lastAmount,
// which is what the request paid (§6.4).
func (s *Service) AcceptPaidUpdate(ctx context.Context, update Update) (*Record, uint64, error) {
	if len(update.ChannelID) != 64 || update.ChannelID != lowerHex(update.ChannelID) {
		return nil, 0, coded(CodeMalformed, errors.New("invalid channelId"))
	}
	// A stale header tip cannot vouch for the deposit or the close deadline: no
	// update is recorded, and the payer pays another way (K1).
	if stale, _ := s.TipStale(); stale {
		return nil, 0, errStaleTip()
	}
	lock := s.channelLock(update.ChannelID)
	lock.Lock()
	defer lock.Unlock()
	// A channel that confirmed once and now awaits again is re-credited from
	// its kept proof alone; the status source and the proof fetcher belong to
	// the scheduler and the payer's status call (CH2-R2-2), never to this request.
	entry, known := s.store.admissionEntry(update.ChannelID)
	record, err := s.creditLockedMode(ctx, update.ChannelID, !(known && entry.State == StateAwaitingConfirmation && entry.Confirmed))
	if err != nil {
		return nil, 0, err
	}
	// Draft §6.4 order: state, stale, exceeds-deposit, insufficient-payment,
	// then the signature; the configured minimum output is a terms check
	// between the amount checks and the signature.
	if err := s.checkUpdateAmounts(record, update); err != nil {
		return nil, 0, err
	}
	signature, err := hex.DecodeString(update.Signature)
	if err != nil || update.Signature != lowerHex(update.Signature) {
		return nil, 0, coded(CodeBadSignature, errors.New("signature must be lowercase hex"))
	}
	if err := verifyUpdateSignature(record, update.Amount, signature); err != nil {
		return nil, 0, coded(CodeBadSignature, err)
	}
	if s.beforeUpdateCommit != nil {
		s.beforeUpdateCommit()
	}
	valid, err := s.recheckRecordProof(ctx, record)
	if err != nil {
		return nil, 0, coded(CodeUnavailable, err)
	}
	if !valid {
		if err := s.deactivate(update.ChannelID, record); err != nil {
			return nil, 0, coded(CodeUnavailable, err)
		}
		return nil, 0, coded(CodeNotCredited, errors.New("deposit proof left the node header chain"))
	}
	debit := update.Amount - record.LastAmount
	next, err := s.store.UpdateFrom(update.ChannelID, record, func(next *Record) error {
		if err := s.checkUpdateAmounts(next, update); err != nil {
			return err
		}
		next.LastSequence = update.Sequence
		next.LastAmount = update.Amount
		next.LatestSignature = update.Signature
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return next, debit, nil
}

// checkUpdateAmounts is every check of §6.4 between the credit and the
// signature, in the draft's order, against the record as it stands.
func (s *Service) checkUpdateAmounts(record *Record, update Update) error {
	switch record.State {
	case StateActive:
	case StateClosing, StateClosed:
		return coded(CodeClosed, errors.New("channel is closed"))
	default:
		return coded(CodeNotCredited, errors.New("channel is not active"))
	}
	if update.Sequence <= record.LastSequence || update.Amount <= record.LastAmount {
		return stale(record)
	}
	if update.Amount > record.DepositValue-record.Fee {
		return coded(CodeExceedsDeposit, errors.New("amount exceeds deposit"))
	}
	if update.Price != 0 && update.Amount-record.LastAmount < update.Price {
		return coded(CodeInsufficientPayment, errors.New("debit is below the route price"))
	}
	payerChange := record.DepositValue - record.Fee - update.Amount
	if update.Amount < s.config.MinOutputSatoshis || (payerChange != 0 && payerChange < s.config.MinOutputSatoshis) {
		return coded(CodeTermsViolation, errors.New("split output is below the configured minimum"))
	}
	return nil
}

func verifyUpdateSignature(record *Record, amount uint64, signature []byte) error {
	payer, err := hex.DecodeString(record.PayerKey)
	if err != nil {
		return err
	}
	node, err := hex.DecodeString(record.NodeKey)
	if err != nil {
		return err
	}
	channelScript, err := ChannelScript(payer, node)
	if err != nil {
		return err
	}
	payerScript, err := P2PKHScript(payer)
	if err != nil {
		return err
	}
	nodeScript, err := P2PKHScript(node)
	if err != nil {
		return err
	}
	split, err := BuildSplit(record.DepositTxID, record.DepositVout, record.DepositValue, record.Fee, amount, channelScript, payerScript, nodeScript)
	if err != nil {
		return err
	}
	digest, err := SignatureHashFor(split)
	if err != nil {
		return err
	}
	payerKey, err := parsePublicKey(record.PayerKey)
	if err != nil {
		return err
	}
	if err := verifyTransactionSignature(signature, digest, payerKey); err != nil {
		return fmt.Errorf("payer split signature: %w", err)
	}
	return nil
}

func (s *Service) StatusFor(ctx context.Context, channelID, payerIdentity string) (*Status, error) {
	record, ok := s.store.Get(channelID)
	if !ok || record.PayerIdentityKey != payerIdentity {
		return nil, coded(CodeUnknownChannel, errors.New("channel not found"))
	}
	if s.beforeStatusLock != nil {
		s.beforeStatusLock()
	}
	lock := s.channelLock(channelID)
	lock.Lock()
	defer lock.Unlock()
	record, ok = s.store.Get(channelID)
	if !ok || record.PayerIdentityKey != payerIdentity {
		return nil, coded(CodeUnknownChannel, errors.New("channel not found"))
	}
	if s.store.IsUnavailable(channelID) {
		return nil, coded(CodeUnavailable, errors.New("channel durability is uncertain until restart"))
	}
	if record.State == StateAwaitingConfirmation || record.State == StateActive {
		if refreshed, err := s.creditLocked(ctx, channelID); err == nil {
			record = refreshed
		} else if ErrorCode(err) == CodeUnavailable {
			return nil, err
		} else if current, exists := s.store.Get(channelID); exists {
			record = current
		}
	}
	credited := uint64(0)
	if record.State == StateActive || record.State == StateClosing || record.State == StateClosed {
		credited = record.DepositValue
	}
	return &Status{State: record.State, CreditedDeposit: credited, NodeAmount: record.LastAmount, LastSequence: record.LastSequence, LockHeight: record.RefundLockTime}, nil
}
