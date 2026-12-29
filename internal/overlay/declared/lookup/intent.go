package lookup

import (
	"bytes"
	"context"
	"errors"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

const (
	pendingRecordMarker byte = 0xa7
	pendingAdmission    byte = 1
	pendingRemoval      byte = 2
	pendingRecordSize        = 2 + chainhash.HashSize + IntentTokenSize
)

// IntentTokenSize is the persisted byte width of one submit-attempt owner.
const IntentTokenSize = 16

// IntentToken uniquely owns the durable transitions created by one engine
// admission attempt.
type IntentToken [IntentTokenSize]byte

type intentTokenContextKey struct{}

// WithIntentToken carries an attempt owner from the engine wrapper to the
// declared lookup callback without changing the upstream callback contract.
func WithIntentToken(ctx context.Context, token IntentToken) context.Context {
	return context.WithValue(ctx, intentTokenContextKey{}, token)
}

// IntentTokenFromContext returns the attempt owner installed by the engine.
func IntentTokenFromContext(ctx context.Context) (IntentToken, bool) {
	if ctx == nil {
		return IntentToken{}, false
	}
	token, ok := ctx.Value(intentTokenContextKey{}).(IntentToken)
	return token, ok
}

// PrepareTransitions persists every transition that the canonical engine may
// apply after a topic manager returns. Callers must invoke it before returning
// admission instructions to the engine.
func (s *LookupService) PrepareTransitions(txid *chainhash.Hash, attempt IntentToken, outputs []uint32, removals []*transaction.Outpoint) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failed || txid == nil {
		return errClearIncomplete
	}
	batch := new(leveldb.Batch)
	seen := make(map[string]struct{}, len(outputs)+len(removals))
	var putErr error
	put := func(outpoint *transaction.Outpoint, kind byte) {
		if outpoint == nil || putErr != nil {
			return
		}
		key := s.pendingKey(outpoint)
		if _, exists := seen[string(key)]; exists {
			return
		}
		seen[string(key)] = struct{}{}
		value, err := s.db.Get(key, nil)
		if err != nil && !isNotFound(err) {
			putErr = err
			return
		}
		record := pendingRecord(kind, txid, attempt)
		if !bytes.Contains(value, record) {
			value = append(value, record...)
		}
		batch.Put(key, value)
	}
	for _, vout := range outputs {
		put(&transaction.Outpoint{Txid: *txid, Index: vout}, pendingAdmission)
	}
	for _, outpoint := range removals {
		put(outpoint, pendingRemoval)
	}
	if putErr != nil {
		return putErr
	}
	if batch.Len() == 0 {
		return nil
	}
	// The output store may commit separately after this returns.
	return s.db.Write(batch, &opt.WriteOptions{Sync: true})
}

func pendingRecord(kind byte, txid *chainhash.Hash, attempt IntentToken) []byte {
	record := make([]byte, pendingRecordSize)
	record[0], record[1] = pendingRecordMarker, kind
	copy(record[2:2+chainhash.HashSize], txid[:])
	copy(record[2+chainhash.HashSize:], attempt[:])
	return record
}

// ReconcileAttempt retires one attempt's surviving intents. applied reports
// whether the engine changed storage for the transition. markDirty is called
// before a batch can delete an applied transition's intent.
func (s *LookupService) ReconcileAttempt(
	attempt IntentToken,
	applied func(*transaction.Outpoint, bool) (bool, error),
	markDirty func(),
) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	batch := new(leveldb.Batch)
	dirty, matched := false, false
	var reconcileErr error
	iter := s.db.NewIterator(util.BytesPrefix(s.pending), nil)
	for iter.Next() {
		key, value := bytes.Clone(iter.Key()), bytes.Clone(iter.Value())
		outpoint, ok := primaryOutpoint(key[len(s.pending):])
		if !ok {
			continue
		}
		remaining, kinds := removePendingAttempt(value, attempt)
		if len(kinds) == 0 {
			continue
		}
		matched = true
		for _, kind := range kinds {
			changed, err := applied(outpoint, kind == pendingRemoval)
			if err != nil {
				reconcileErr = errors.Join(reconcileErr, err)
				changed = true
			}
			dirty = dirty || changed
		}
		if len(remaining) == 0 {
			batch.Delete(key)
		} else {
			batch.Put(key, remaining)
		}
	}
	iterErr := iter.Error()
	iter.Release()
	if iterErr != nil {
		return errors.Join(reconcileErr, iterErr)
	}
	if !matched {
		return reconcileErr
	}
	if dirty {
		markDirty()
		batch.Put(s.dirtyKey, []byte{1})
	}
	return errors.Join(reconcileErr, s.db.Write(batch, nil))
}

func removePendingAttempt(value []byte, attempt IntentToken) (remaining []byte, kinds []byte) {
	for i := 0; i < len(value); {
		if i+pendingRecordSize <= len(value) && value[i] == pendingRecordMarker {
			record := value[i : i+pendingRecordSize]
			if bytes.Equal(record[2+chainhash.HashSize:], attempt[:]) {
				kinds = append(kinds, record[1])
			} else {
				remaining = append(remaining, record...)
			}
			i += pendingRecordSize
			continue
		}
		remaining = append(remaining, value[i])
		i++
	}
	return remaining, kinds
}

func removePendingTransition(value []byte, kind byte, txid *chainhash.Hash, attempt IntentToken) (remaining []byte, matched bool) {
	want := pendingRecord(kind, txid, attempt)
	for i := 0; i < len(value); {
		if i+pendingRecordSize <= len(value) && value[i] == pendingRecordMarker {
			record := value[i : i+pendingRecordSize]
			if !matched && bytes.Equal(record, want) {
				matched = true
			} else {
				remaining = append(remaining, record...)
			}
			i += pendingRecordSize
			continue
		}
		remaining = append(remaining, value[i])
		i++
	}
	return remaining, matched
}

func (s *LookupService) retirePendingTransitionBatch(batch *leveldb.Batch, outpoint *transaction.Outpoint, kind byte, txid *chainhash.Hash, attempt *IntentToken) error {
	if outpoint == nil || txid == nil || attempt == nil {
		return nil
	}
	key := s.pendingKey(outpoint)
	value, err := s.db.Get(key, nil)
	if isNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	remaining, matched := removePendingTransition(value, kind, txid, *attempt)
	if !matched {
		return nil
	}
	if len(remaining) == 0 {
		batch.Delete(key)
	} else {
		batch.Put(key, remaining)
	}
	return nil
}

// ConfirmTransition idempotently confirms that a successful callback retired
// exactly its own durable transition. The callback's index mutation performs
// the same retirement in its atomic batch; this second check closes the
// coordinator lifetime only after that batch has returned successfully.
func (s *LookupService) ConfirmTransition(outpoint *transaction.Outpoint, removal bool, txid *chainhash.Hash, attempt IntentToken) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failed {
		return errClearIncomplete
	}
	kind := pendingAdmission
	if removal {
		kind = pendingRemoval
	}
	batch := new(leveldb.Batch)
	if err := s.retirePendingTransitionBatch(batch, outpoint, kind, txid, &attempt); err != nil {
		return err
	}
	return s.db.Write(batch, nil)
}

func (s *LookupService) pendingKey(outpoint *transaction.Outpoint) []byte {
	return append(bytes.Clone(s.pending), declared.PrimaryKey(outpoint.Txid, outpoint.Index)...)
}

func (s *LookupService) pendingKeyFromPrimary(primary []byte) []byte {
	return append(bytes.Clone(s.pending), primary[len(s.primary):]...)
}

func (s *LookupService) recoverPendingIntent() error {
	iter := s.db.NewIterator(util.BytesPrefix(s.pending), nil)
	pending := iter.First()
	err := iter.Error()
	iter.Release()
	if err != nil || !pending {
		return err
	}
	return s.MarkDirty()
}

// PendingIntentCount returns the number of in-flight namespace transitions.
func (s *LookupService) PendingIntentCount() (int, error) {
	iter := s.db.NewIterator(util.BytesPrefix(s.pending), nil)
	defer iter.Release()
	count := 0
	for iter.Next() {
		value, records := iter.Value(), 0
		for i := 0; i < len(value); {
			if i+pendingRecordSize <= len(value) && value[i] == pendingRecordMarker {
				records++
				i += pendingRecordSize
				continue
			}
			i++
		}
		if records == 0 {
			records = 1
		}
		count += records
	}
	return count, iter.Error()
}

func (s *LookupService) finishReindex(ctx context.Context, covered bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	batch := new(leveldb.Batch)
	iter := s.db.NewIterator(util.BytesPrefix(s.pending), nil)
	for iter.Next() {
		batch.Delete(append([]byte(nil), iter.Key()...))
	}
	err := iter.Error()
	iter.Release()
	if err != nil {
		return err
	}
	batch.Delete(s.dirtyKey)
	version := byte(1)
	if covered {
		version = completeCoverageVersion
	}
	batch.Put(s.completeKey, []byte{version})
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.db.Write(batch, &opt.WriteOptions{Sync: true})
}
