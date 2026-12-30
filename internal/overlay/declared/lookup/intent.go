package lookup

import (
	"bytes"
	"context"
	"errors"
	"sync"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/BSVanon/Anvil/internal/overlay/overlayctx"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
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

const IntentTokenSize = overlayctx.IntentTokenSize

type IntentToken = overlayctx.IntentToken

func WithIntentToken(ctx context.Context, token IntentToken) context.Context {
	return overlayctx.WithIntentToken(ctx, token)
}

func IntentTokenFromContext(ctx context.Context) (IntentToken, bool) {
	return overlayctx.IntentTokenFromContext(ctx)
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
		value, err := storage.ReadResult(s.db.Get(key, nil))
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

type pendingTransition struct {
	kind    byte
	txid    chainhash.Hash
	attempt IntentToken
}

func filterPending(value []byte, keep func(pendingTransition) bool) (remaining []byte, unknown bool) {
	for len(value) != 0 {
		if len(value) < pendingRecordSize || value[0] != pendingRecordMarker {
			remaining = append(remaining, value[0])
			value = value[1:]
			unknown = true
			continue
		}
		record := pendingTransition{kind: value[1]}
		copy(record.txid[:], value[2:2+chainhash.HashSize])
		copy(record.attempt[:], value[2+chainhash.HashSize:pendingRecordSize])
		if keep(record) {
			remaining = append(remaining, value[:pendingRecordSize]...)
		}
		value = value[pendingRecordSize:]
	}
	return remaining, unknown
}

type pendingCompletion struct {
	fenced, keep bool
	intent       *IntentToken
}

// readPendingCompletion checks completion ownership once per transaction.
// An unreadable owed record may still own the token, so keep all its intents.
func (s *LookupService) readPendingCompletion(txid chainhash.Hash) (pendingCompletion, error) {
	if s.storage == nil {
		return pendingCompletion{}, nil
	}
	manager := s.DeclaredManager()
	if store, ok := s.storage.(interface {
		ReadOwed(storage.OwedPair) (*storage.OwedRecord, error)
		HasOwed(string, *chainhash.Hash) (bool, error)
	}); ok {
		owed, err := store.ReadOwed(storage.OwedPair{Topic: manager, Txid: txid})
		if err != nil {
			present, probeErr := store.HasOwed(manager, &txid)
			if present {
				return pendingCompletion{fenced: true, keep: true}, nil
			}
			return pendingCompletion{keep: true}, errors.Join(err, probeErr)
		}
		if owed != nil {
			return pendingCompletion{fenced: true, intent: owed.Intent, keep: owed.BootSweep}, nil
		}
	}
	applied, err := s.storage.DoesAppliedTransactionExist(context.Background(), &overlay.AppliedTransaction{
		Topic: manager, Txid: &txid,
	})
	return pendingCompletion{fenced: applied, keep: err != nil}, err
}

func (s *LookupService) pendingCompletionCheck() func(pendingTransition) (bool, bool, error) {
	cache := make(map[chainhash.Hash]func() (pendingCompletion, error))
	return func(record pendingTransition) (fenced, keep bool, err error) {
		read := cache[record.txid]
		if read == nil {
			read = sync.OnceValues(func() (pendingCompletion, error) {
				return s.readPendingCompletion(record.txid)
			})
			cache[record.txid] = read
		}
		state, err := read()
		return state.fenced, state.keep || (state.intent != nil && *state.intent == record.attempt), err
	}
}

func updatePending(batch *leveldb.Batch, key, value, remaining []byte) {
	if len(remaining) == len(value) {
		return
	}
	if len(remaining) == 0 {
		batch.Delete(key)
	} else {
		batch.Put(key, remaining)
	}
}

// ReconcileAttempt retires one attempt's intents unless S4 owns their token.
// For an unfenced transition, applied reports whether the engine changed storage.
func (s *LookupService) ReconcileAttempt(attempt IntentToken, applied func(*transaction.Outpoint, bool) (bool, error), markDirty func()) error {
	completion := s.pendingCompletionCheck()
	return s.reconcilePending(&attempt, func(record pendingTransition, outpoint *transaction.Outpoint) (keep, dirty bool, err error) {
		fenced, keep, err := completion(record)
		if err != nil || fenced {
			return keep, false, err
		}
		changed, err := applied(outpoint, record.kind == pendingRemoval)
		return false, changed || err != nil, err
	}, markDirty)
}

// ReconcileCompletedAttempt retires the remaining intents for a pair whose
// replay has finished its callbacks, before the owed record is cleared.
func (s *LookupService) ReconcileCompletedAttempt(txid chainhash.Hash, attempt IntentToken) error {
	return s.reconcilePending(&attempt, func(record pendingTransition, _ *transaction.Outpoint) (bool, bool, error) {
		return record.txid != txid, false, nil
	}, nil)
}

// ReconcileUndecodableAttempt retires only the intents for the damaged pair.
// The caller holds the owed write lock and has checked damage and the applied fence.
func (s *LookupService) ReconcileUndecodableAttempt(txid chainhash.Hash) error {
	return s.ReconcileSweptAttempt(txid)
}

func (s *LookupService) reconcilePending(attempt *IntentToken, disposition func(pendingTransition, *transaction.Outpoint) (keep, dirty bool, err error), markDirty func()) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	batch := new(leveldb.Batch)
	dirty := false
	var reconcileErr error
	iter := s.db.NewIterator(util.BytesPrefix(s.pending), nil)
	defer iter.Release()
	for iter.Next() {
		key, value := iter.Key(), iter.Value()
		outpoint, ok := primaryOutpoint(key[len(s.pending):])
		if !ok {
			continue
		}
		remaining, _ := filterPending(value, func(record pendingTransition) bool {
			if attempt != nil && record.attempt != *attempt {
				return true
			}
			keep, changed, err := disposition(record, outpoint)
			dirty = dirty || changed
			reconcileErr = errors.Join(reconcileErr, err)
			return keep
		})
		updatePending(batch, key, value, remaining)
	}
	if err := storage.WrapReadError(iter.Error()); err != nil {
		return errors.Join(reconcileErr, err)
	}
	if batch.Len() == 0 {
		return reconcileErr
	}
	if dirty {
		markDirty()
		batch.Put(s.dirtyKey, []byte{1})
	}
	return errors.Join(reconcileErr, s.db.Write(batch, nil))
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
	value, err := storage.ReadResult(s.db.Get(key, nil))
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
	return storage.ReadResult(count, iter.Error())
}

func (s *LookupService) finishReindex(ctx context.Context, covered bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	batch := new(leveldb.Batch)
	iter := s.db.NewIterator(util.BytesPrefix(s.pending), nil)
	for iter.Next() {
		batch.Delete(append([]byte(nil), iter.Key()...))
	}
	err := storage.WrapReadError(iter.Error())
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
