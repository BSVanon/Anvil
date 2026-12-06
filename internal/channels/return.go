package channels

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/bsv-blockchain/go-sdk/transaction"
)

// CH2-E: early return of the whole deposit (draft open question 2, Robert yes
// 2026-12-04). The payer adds returnSig, its ALL|FORKID signature over the
// zero-amount split (one output, the payer's V − F), to a close request. On a
// channel with no accepted update the node co-signs and broadcasts it like a
// close. On a channel with updates it does so only after the operator marked
// the channel for return (MarkReturn); unmarked, §7.2 applies and the latest
// split closes. The node never relies on the payer's view of the split: it
// rebuilds the return from the record and verifies returnSig against P over it.

// returnFor rebuilds the zero-amount split from the record's own keys.
func returnFor(record *Record) (*transaction.Transaction, error) {
	payer, err := hex.DecodeString(record.PayerKey)
	if err != nil {
		return nil, err
	}
	node, err := hex.DecodeString(record.NodeKey)
	if err != nil {
		return nil, err
	}
	channelScript, err := ChannelScript(payer, node)
	if err != nil {
		return nil, err
	}
	payerScript, err := P2PKHScript(payer)
	if err != nil {
		return nil, err
	}
	return BuildReturn(record.DepositTxID, record.DepositVout, record.DepositValue, record.Fee, channelScript, payerScript)
}

// verifyReturnSig checks the payer's signature over the node's own rebuilt
// return; a signature over any other split is bad-signature.
func verifyReturnSig(record *Record, payerSig []byte) (*transaction.Transaction, error) {
	split, err := returnFor(record)
	if err != nil {
		return nil, fmt.Errorf("rebuild return: %w", err)
	}
	digest, err := SignatureHashFor(split)
	if err != nil {
		return nil, err
	}
	payerKey, err := parsePublicKey(record.PayerKey)
	if err != nil {
		return nil, fmt.Errorf("stored payer key: %w", err)
	}
	if err := verifyTransactionSignature(payerSig, digest, payerKey); err != nil {
		return nil, coded(CodeBadSignature, err)
	}
	return split, nil
}

// returnBuilder is the closeBuilder for a verified return: the node adds its
// signature to the payer's over the zero-amount split.
func (s *Service) returnBuilder(payerSig []byte) closeBuilder {
	return func(ctx context.Context, record *Record) (*transaction.Transaction, error) {
		split, err := verifyReturnSig(record, payerSig)
		if err != nil {
			return nil, err
		}
		digest, err := SignatureHashFor(split)
		if err != nil {
			return nil, err
		}
		nodeSig, err := s.signNodeDigest(ctx, record.ChannelID, record.PayerIdentityKey, digest)
		if err != nil {
			return nil, fmt.Errorf("sign return: %w", err)
		}
		return BuildClose(split, payerSig, nodeSig)
	}
}

// returnAllowed: a return closes a channel with no accepted update, or one the
// operator marked for return.
func returnAllowed(record *Record) bool {
	return record.LastSequence == 0 || record.ReturnMarked
}

// MarkReturn is the operator's choice to give the deposit back (CH2-F admin
// route and CLI): the scheduler stops closing the channel at L − M and the
// payer's next close with returnSig is honoured. Only an active or
// awaiting-confirmation channel can be marked; a closing or closed one is closed.
func (s *Service) MarkReturn(ctx context.Context, channelID string) (*Record, error) {
	lock := s.channelLock(channelID)
	lock.Lock()
	defer lock.Unlock()
	record, ok := s.store.Get(channelID)
	if !ok {
		return nil, coded(CodeUnknownChannel, errors.New("channel not found"))
	}
	if s.store.IsUnavailable(channelID) {
		return nil, coded(CodeUnavailable, errors.New("channel durability is uncertain until restart"))
	}
	switch record.State {
	case StateClosing, StateClosed:
		return nil, coded(CodeClosed, errors.New("channel is closed"))
	case StateActive, StateAwaitingConfirmation:
	default:
		return nil, coded(CodeNotCredited, errors.New("channel is not active"))
	}
	if record.ReturnMarked {
		return record, nil
	}
	return s.store.Update(channelID, func(next *Record) error {
		if next.State != StateActive && next.State != StateAwaitingConfirmation {
			return coded(CodeClosed, errors.New("channel changed under the mark"))
		}
		next.ReturnMarked = true
		return nil
	})
}
