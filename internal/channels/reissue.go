package channels

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/bsv-blockchain/go-sdk/transaction"
)

func (s *Service) Reissue(ctx context.Context, channelID, payerIdentity string, twinBEEF []byte, twinVout uint32) (*OpenResponse, error) {
	s.admissionMu.Lock()
	defer s.admissionMu.Unlock()
	if err := s.checkBEEFSize(twinBEEF); err != nil {
		return nil, err
	}
	if err := s.pruneExpired(ctx); err != nil {
		return nil, err
	}
	lock := s.channelLock(channelID)
	lock.Lock()
	defer lock.Unlock()
	record, ok := s.store.Get(channelID)
	if !ok || record.PayerIdentityKey != payerIdentity {
		return nil, coded(CodeUnknownChannel, errors.New("channel not found"))
	}
	if (record.State != StateOpened && record.State != StateAwaitingConfirmation) || record.LastSequence != 0 || record.LastAmount != 0 || len(record.DepositBEEF) == 0 {
		return nil, coded(CodeReissueRefused, errors.New("channel cannot be reissued"))
	}
	twin, err := parseAtomicBEEF(ctx, twinBEEF, s.chain)
	if err != nil || twin.MerklePath == nil || twin.TxID().String() == record.DepositTxID {
		return nil, coded(CodeReissueRefused, errors.New("twin is not a confirmed replacement"))
	}
	if depth, depthErr := confirmedDepth(ctx, twin, s.chain); depthErr != nil || depth < 1 {
		return nil, coded(CodeReissueRefused, errors.New("twin is not confirmed"))
	}
	_, original, _, err := transaction.ParseBeef(record.DepositBEEF)
	if err != nil || original == nil || twinVout != record.DepositVout || !sameReissueTransaction(original, twin) {
		return nil, coded(CodeReissueRefused, errors.New("twin changes the unsigned deposit"))
	}
	replacement := cloneRecord(record)
	replacement.DepositTxID = twin.TxID().String()
	replacement.DepositVout = twinVout
	if err := validateDeposit(twin, replacement, false); err != nil {
		return nil, coded(CodeReissueRefused, err)
	}
	refund, err := refundFor(replacement)
	if err != nil {
		return nil, coded(CodeReissueRefused, err)
	}
	digest, err := SignatureHashFor(refund)
	if err != nil {
		return nil, err
	}
	signature, err := s.signNodeDigest(ctx, channelID, record.PayerIdentityKey, digest)
	if err != nil {
		return nil, err
	}
	nodeKey, err := parsePublicKey(record.NodeKey)
	if err != nil || verifyTransactionSignature(signature, digest, nodeKey) != nil {
		return nil, fmt.Errorf("wallet returned an invalid reissued refund signature")
	}
	signatureHex := hex.EncodeToString(signature)
	if s.beforeReissueCommit != nil {
		s.beforeReissueCommit()
	}
	valid, err := s.recheckProof(ctx, twin)
	if err != nil {
		return nil, coded(CodeUnavailable, err)
	}
	if !valid {
		return nil, coded(CodeReissueRefused, errors.New("twin proof left the node header chain"))
	}
	_, err = s.store.Update(channelID, func(next *Record) error {
		if (next.State != StateOpened && next.State != StateAwaitingConfirmation) || next.LastSequence != 0 || next.LastAmount != 0 || len(next.DepositBEEF) == 0 {
			return coded(CodeReissueRefused, errors.New("channel can no longer be reissued"))
		}
		next.DepositTxID = replacement.DepositTxID
		next.DepositVout = twinVout
		next.DepositBEEF = append([]byte(nil), twinBEEF...)
		next.ConfirmationBEEF = append([]byte(nil), twinBEEF...)
		next.RefundSignature = signatureHex
		next.State = StateActive
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &OpenResponse{ChannelID: channelID, RefundSig: signatureHex}, nil
}

func sameOutpoints(a, b *transaction.Transaction) bool {
	if a == nil || b == nil || len(a.Inputs) != len(b.Inputs) {
		return false
	}
	for i := range a.Inputs {
		left, right := a.Inputs[i], b.Inputs[i]
		if left == nil || right == nil || left.SourceTXID == nil || right.SourceTXID == nil ||
			*left.SourceTXID != *right.SourceTXID || left.SourceTxOutIndex != right.SourceTxOutIndex {
			return false
		}
	}
	return true
}

func sameReissueTransaction(a, b *transaction.Transaction) bool {
	if a == nil || b == nil || a.Version != b.Version || a.LockTime != b.LockTime ||
		len(a.Inputs) != len(b.Inputs) || len(a.Outputs) != len(b.Outputs) || !sameOutpoints(a, b) {
		return false
	}
	for i := range a.Inputs {
		if a.Inputs[i].SequenceNumber != b.Inputs[i].SequenceNumber {
			return false
		}
	}
	for i := range a.Outputs {
		left, right := a.Outputs[i], b.Outputs[i]
		if left == nil || right == nil || left.LockingScript == nil || right.LockingScript == nil ||
			left.Satoshis != right.Satoshis || !left.LockingScript.Equals(right.LockingScript) {
			return false
		}
	}
	return true
}
