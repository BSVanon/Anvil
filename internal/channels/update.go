package channels

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
)

func (s *Service) AcceptUpdate(ctx context.Context, update Update) (*Record, error) {
	if len(update.ChannelID) != 64 || update.ChannelID != lowerHex(update.ChannelID) {
		return nil, coded(CodeMalformed, errors.New("invalid channelId"))
	}
	lock := s.channelLock(update.ChannelID)
	lock.Lock()
	defer lock.Unlock()
	record, err := s.creditLocked(ctx, update.ChannelID)
	if err != nil {
		return nil, err
	}
	if record.State != StateActive {
		return nil, coded(CodeNotCredited, errors.New("channel is not active"))
	}
	if update.Amount > record.DepositValue-record.Fee {
		return nil, coded(CodeExceedsDeposit, errors.New("amount exceeds deposit"))
	}
	payerChange := record.DepositValue - record.Fee - update.Amount
	if update.Amount < s.config.MinOutputSatoshis || (payerChange != 0 && payerChange < s.config.MinOutputSatoshis) {
		return nil, coded(CodeTermsViolation, errors.New("split output is below the configured minimum"))
	}
	if update.Sequence <= record.LastSequence || update.Amount <= record.LastAmount {
		return nil, coded(CodeStale, errors.New("sequence and amount must both increase"))
	}
	signature, err := hex.DecodeString(update.Signature)
	if err != nil || update.Signature != lowerHex(update.Signature) {
		return nil, coded(CodeBadSignature, errors.New("signature must be lowercase hex"))
	}
	if err := verifyUpdateSignature(record, update.Amount, signature); err != nil {
		return nil, coded(CodeBadSignature, err)
	}
	if s.beforeUpdateCommit != nil {
		s.beforeUpdateCommit()
	}
	valid, err := s.recheckRecordProof(ctx, record)
	if err != nil {
		return nil, coded(CodeUnavailable, err)
	}
	if !valid {
		if err := s.deactivate(update.ChannelID, record); err != nil {
			return nil, coded(CodeUnavailable, err)
		}
		return nil, coded(CodeNotCredited, errors.New("deposit proof left the node header chain"))
	}
	return s.store.Update(update.ChannelID, func(next *Record) error {
		if next.State != StateActive {
			return coded(CodeNotCredited, errors.New("channel is not active"))
		}
		if update.Amount > next.DepositValue-next.Fee {
			return coded(CodeExceedsDeposit, errors.New("amount exceeds deposit"))
		}
		payerChange := next.DepositValue - next.Fee - update.Amount
		if update.Amount < s.config.MinOutputSatoshis || (payerChange != 0 && payerChange < s.config.MinOutputSatoshis) {
			return coded(CodeTermsViolation, errors.New("split output is below the configured minimum"))
		}
		if update.Sequence <= next.LastSequence || update.Amount <= next.LastAmount {
			return coded(CodeStale, errors.New("sequence and amount must both increase"))
		}
		next.LastSequence = update.Sequence
		next.LastAmount = update.Amount
		next.LatestSignature = update.Signature
		return nil
	})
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
