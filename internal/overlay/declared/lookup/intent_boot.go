package lookup

import (
	"errors"
	"sync"

	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

func (s *LookupService) recoverPendingIntent() error {
	batch := new(leveldb.Batch)
	dirty := false
	iter := s.db.NewIterator(util.BytesPrefix(s.pending), nil)
	defer iter.Release()
	completion := s.pendingCompletionCheck()
	hasOutput := s.pendingStoredCheck()
	for iter.Next() {
		var readErr error
		remaining, unknown := filterPending(iter.Value(), func(record pendingTransition) bool {
			fenced, keep, err := completion(record)
			readErr = errors.Join(readErr, err)
			if !fenced {
				stored, err := hasOutput(record.txid)
				readErr = errors.Join(readErr, err)
				dirty = dirty || stored
			}
			return keep || !fenced
		})
		if readErr != nil {
			return readErr
		}
		dirty = dirty || unknown || len(iter.Value()) == 0
		updatePending(batch, iter.Key(), iter.Value(), remaining)
	}
	if err := storage.WrapReadError(iter.Error()); err != nil {
		return err
	}
	if dirty {
		batch.Put(s.dirtyKey, []byte{1})
	}
	if batch.Len() == 0 {
		return nil
	}
	return s.db.Write(batch, &opt.WriteOptions{Sync: true})
}

func (s *LookupService) pendingStoredCheck() func(chainhash.Hash) (bool, error) {
	store, ok := s.storage.(interface {
		HasStoredTransaction(string, *chainhash.Hash) (bool, error)
	})
	if !ok {
		return func(chainhash.Hash) (bool, error) { return true, nil }
	}
	return s.cachePendingStored(store.HasStoredTransaction)
}

func (s *LookupService) cachePendingStored(hasStored func(string, *chainhash.Hash) (bool, error)) func(chainhash.Hash) (bool, error) {
	cache := make(map[chainhash.Hash]func() (bool, error))
	return func(txid chainhash.Hash) (bool, error) {
		read := cache[txid]
		if read == nil {
			read = sync.OnceValues(func() (bool, error) {
				return hasStored(s.DeclaredManager(), &txid)
			})
			cache[txid] = read
		}
		return read()
	}
}

// RetireOrphanedBootIntents clears transitions with no debt, fence or output.
func (s *LookupService) RetireOrphanedBootIntents(hasStored func(string, *chainhash.Hash) (bool, error)) error {
	completion := s.pendingCompletionCheck()
	hasOutput := s.cachePendingStored(hasStored)
	return s.reconcilePending(nil, func(record pendingTransition, _ *transaction.Outpoint) (bool, bool, error) {
		fenced, keep, err := completion(record)
		if fenced || keep || err != nil {
			return true, false, err
		}
		stored, err := hasOutput(record.txid)
		return stored || err != nil, false, err
	}, nil)
}

// ReconcileSweptAttempt retires all tokens for a reconstructed admission.
func (s *LookupService) ReconcileSweptAttempt(txid chainhash.Hash) error {
	return s.reconcilePending(nil, func(record pendingTransition, _ *transaction.Outpoint) (bool, bool, error) {
		return record.txid != txid, false, nil
	}, nil)
}
