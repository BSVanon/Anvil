package channels

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/bsv-blockchain/go-sdk/transaction"
)

// Broadcaster sends a close transaction through the node's broadcaster walk.
// A nil error means the network has the bytes (accepted or already known).
type Broadcaster interface {
	BroadcastClose(raw []byte) error
}

// closeBuilder builds the transaction a close broadcasts from the record
// alone: the latest split (buildClose) or the payer's return (CH2-E).
type closeBuilder func(ctx context.Context, record *Record) (*transaction.Transaction, error)

// validateCloseState checks the close fields against the state (CH2-B).
func validateCloseState(r *Record) error {
	switch r.State {
	case StateClosing, StateClosed:
		if r.CloseTxID == "" || r.CloseTx == "" {
			return fmt.Errorf("closing channel lacks its close transaction")
		}
		tx, err := transaction.NewTransactionFromHex(r.CloseTx)
		if err != nil || tx.TxID().String() != r.CloseTxID {
			return fmt.Errorf("close transaction does not match its txid")
		}
		if r.State == StateClosed && len(r.CloseBEEF) == 0 {
			return fmt.Errorf("closed channel lacks its proof")
		}
	default:
		if r.CloseTxID != "" || r.CloseTx != "" || len(r.CloseBEEF) != 0 || r.CloseBroadcastHeight != 0 {
			return fmt.Errorf("open channel carries close state")
		}
	}
	return nil
}

// splitFor rebuilds the §4.4 split for amount from the record's own keys.
func splitFor(record *Record, amount uint64) (*transaction.Transaction, error) {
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
	nodeScript, err := P2PKHScript(node)
	if err != nil {
		return nil, err
	}
	return BuildSplit(record.DepositTxID, record.DepositVout, record.DepositValue, record.Fee, amount, channelScript, payerScript, nodeScript)
}

// buildClose adds the node's signature to the latest accepted split (§7.1).
// It is built from nothing but the stored update and its signature.
func (s *Service) buildClose(ctx context.Context, record *Record) (*transaction.Transaction, error) {
	if record.LastSequence == 0 {
		return nil, coded(CodeNothingToClose, errors.New("no accepted update"))
	}
	split, err := splitFor(record, record.LastAmount)
	if err != nil {
		return nil, fmt.Errorf("rebuild latest split: %w", err)
	}
	payerSig, err := hex.DecodeString(record.LatestSignature)
	if err != nil {
		return nil, fmt.Errorf("decode latest signature: %w", err)
	}
	digest, err := SignatureHashFor(split)
	if err != nil {
		return nil, err
	}
	nodeSig, err := s.signNodeDigest(ctx, record.ChannelID, record.PayerIdentityKey, digest)
	if err != nil {
		return nil, fmt.Errorf("sign close: %w", err)
	}
	return BuildClose(split, payerSig, nodeSig)
}

// prepareClose marks the channel closing with its close transaction, durably
// and before any broadcast, so no further update is accepted and a restart
// rebroadcasts the same bytes. A closing or closed record is answered as is.
// build is the latest split when nil.
func (s *Service) prepareClose(ctx context.Context, channelID string, build closeBuilder) (*Record, error) {
	lock := s.channelLock(channelID)
	lock.Lock()
	defer lock.Unlock()
	return s.prepareCloseLocked(ctx, channelID, build)
}

// prepareCloseLocked is prepareClose under the caller's channel lock.
func (s *Service) prepareCloseLocked(ctx context.Context, channelID string, build closeBuilder) (*Record, error) {
	return s.prepareCloseMode(ctx, channelID, build, false)
}

// prepareCloseMode: returning is true for the payer's verified cooperative
// return, which may also close a funded awaiting-confirmation channel that has
// no accepted update (K5): nothing is owed, the deposit just goes back.
func (s *Service) prepareCloseMode(ctx context.Context, channelID string, build closeBuilder, returning bool) (*Record, error) {
	if build == nil {
		build = s.buildClose
	}
	record, ok := s.store.Get(channelID)
	if !ok {
		return nil, coded(CodeUnknownChannel, errors.New("channel not found"))
	}
	if s.store.IsUnavailable(channelID) {
		return nil, coded(CodeUnavailable, errors.New("channel durability is uncertain until restart"))
	}
	switch record.State {
	case StateClosing, StateClosed:
		return record, nil
	case StateActive:
	case StateAwaitingConfirmation:
		// An accepted update is closed from the stored split whether or not
		// the deposit re-credits (CH2-C1): the node's earnings must not fall
		// to the payer's refund at L. Without one there is nothing to close,
		// except the payer's own return (K5).
		if record.LastSequence == 0 && !returning {
			return nil, coded(CodeNotCredited, errors.New("channel is not active"))
		}
	default:
		return nil, coded(CodeNotCredited, errors.New("channel is not active"))
	}
	closeTx, err := build(ctx, record)
	if err != nil {
		return nil, err
	}
	raw, txid := closeTx.Hex(), closeTx.TxID().String()
	return s.store.Update(channelID, func(next *Record) error {
		if next.State != record.State || next.LastSequence != record.LastSequence {
			return coded(CodeStale, errors.New("channel changed under the close"))
		}
		next.State, next.CloseTx, next.CloseTxID = StateClosing, raw, txid
		return nil
	})
}

// broadcastClose sends the stored close bytes and records the tip they were
// accepted at, so the scheduler sends them once per new block.
func (s *Service) broadcastClose(record *Record, tip uint32, broadcaster Broadcaster) error {
	raw, err := hex.DecodeString(record.CloseTx)
	if err != nil {
		return fmt.Errorf("decode stored close: %w", err)
	}
	if err := broadcaster.BroadcastClose(raw); err != nil {
		return err
	}
	_, err = s.store.Update(record.ChannelID, func(next *Record) error {
		if next.State == StateClosing && next.CloseBroadcastHeight < tip {
			next.CloseBroadcastHeight = tip
		}
		return nil
	})
	return err
}

// confirmClose asks the proof source for the close and, once a merkle proof
// verifies against the node's own headers, marks the record closed with it.
// Anything short of that is "not yet": the caller tries again next block.
func (s *Service) confirmClose(ctx context.Context, record *Record) (bool, error) {
	beef, _, err := s.fetchBEEFBounded(ctx, record.CloseTxID)
	if err != nil || len(beef) == 0 {
		return false, err
	}
	if err := s.checkBEEFSize(beef); err != nil {
		return false, err
	}
	tx, err := parseAtomicBEEF(ctx, beef, s.chain)
	if err != nil {
		return false, err
	}
	if tx.TxID().String() != record.CloseTxID {
		return false, fmt.Errorf("close proof names another transaction")
	}
	if _, err := confirmedDepth(ctx, tx, s.chain); err != nil {
		return false, nil
	}
	var confirmedAt uint32
	if tx.MerklePath != nil {
		confirmedAt = tx.MerklePath.BlockHeight
	}
	_, err = s.store.Update(record.ChannelID, func(next *Record) error {
		if next.State == StateClosing {
			next.State, next.CloseBEEF, next.CloseConfirmedHeight = StateClosed, beef, confirmedAt
		}
		return nil
	})
	return err == nil, err
}
