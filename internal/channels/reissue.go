package channels

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"

	"github.com/bsv-blockchain/go-sdk/transaction"
)

func (s *Service) Reissue(ctx context.Context, channelID string, twinBEEF []byte, twinVout uint32) (*OpenResponse, error) {
	record, ok := s.store.Get(channelID)
	if !ok {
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
	if err != nil || original == nil || !sameOutpoints(original, twin) {
		return nil, coded(CodeReissueRefused, errors.New("twin spends different inputs"))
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
	left := outpoints(a)
	right := outpoints(b)
	if len(left) != len(a.Inputs) || len(right) != len(b.Inputs) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

func outpoints(tx *transaction.Transaction) []string {
	items := make([]string, 0, len(tx.Inputs))
	for _, input := range tx.Inputs {
		if input == nil || input.SourceTXID == nil {
			return nil
		}
		items = append(items, fmt.Sprintf("%s:%d", input.SourceTXID, input.SourceTxOutIndex))
	}
	sort.Strings(items)
	return items
}
