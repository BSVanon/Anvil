package lookups

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

const mbPublicPageSize = 128

var errMBGenerationChanged = errors.New("messagebox public index generation changed")
var mbPublicWorkers sync.Map // *leveldb.DB -> *mbPublicIndex

// StartPublicAdvertIndex starts the worker on the engine's MessageBox lookup.
// The returned function stops it and waits before the caller closes the DB.
func (s *MessageBoxLookupService) StartPublicAdvertIndex(store *storage.Storage) func() {
	if store == nil || !store.UsesDatabase(s.db) {
		return func() {}
	}
	idx := newMBPublicIndex(s.db, store)
	if _, exists := mbPublicWorkers.LoadOrStore(s.db, idx); exists {
		return func() {}
	}
	if !s.publicIndex.CompareAndSwap(nil, idx) {
		mbPublicWorkers.CompareAndDelete(s.db, idx)
		return func() {}
	}
	stop := idx.start()
	return func() {
		stop()
		mbPublicWorkers.CompareAndDelete(s.db, idx)
	}
}

func (idx *mbPublicIndex) start() func() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			if idx.ready.Load() != nil {
				select {
				case <-ctx.Done():
				case <-idx.wake:
				}
				continue
			}
			if err := idx.rebuild(ctx); err != nil && !errors.Is(err, errMBGenerationChanged) {
				mbRebuildPause(ctx, 25*time.Millisecond)
			}
		}
	}()
	return func() {
		cancel()
		<-done
		idx.mu.Lock()
		defer idx.mu.Unlock()
		idx.stopped = true
		idx.ready.Store(nil)
	}
}

func mbRebuildPause(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (idx *mbPublicIndex) rebuild(ctx context.Context) error {
	idx.mu.Lock()
	generation := idx.generation
	keys, err := idx.snapshot()
	idx.mu.Unlock()
	if err != nil {
		return err
	}
	defer keys.Release()

	// Enumerate a fixed set of keys. New writes are maintained by callbacks
	// and can't extend this pass, even when they sort ahead of the cursor.
	for _, prefix := range []string{mbItemPrefix, mbPublicPrefix, mbPublicReverse} {
		scan := util.BytesPrefix([]byte(prefix))
		for {
			page, err := mbRebuildKeys(keys, scan)
			if err != nil {
				return err
			}
			if len(page) == 0 {
				break
			}
			var malformed uint64
			if err := idx.rebuildTurn(ctx, generation, func(view mbPublicView, batch *leveldb.Batch) error {
				malformed = 0 // Count the final attempt, including locked fallback.
				for _, key := range page {
					badItem, err := reconcilePublicKey(view, batch, prefix, key)
					if err != nil {
						return err
					}
					if prefix == mbItemPrefix && badItem {
						malformed++
					}
				}
				return nil
			}, nil); err != nil {
				return err
			}
			idx.failures.Add(malformed)
			scan.Start = append(page[len(page)-1], 0)
			if err := mbRebuildPause(ctx, time.Millisecond); err != nil {
				return err
			}
		}
	}
	nonce := rand.Text()
	return idx.rebuildTurn(ctx, generation, func(view mbPublicView, batch *leveldb.Batch) error {
		// The bounded pending set and marker commit share mu, so no callback
		// can add an outpoint between the drain and nonce publication.
		for op := range idx.pending {
			if _, err := reconcilePublicOutpoint(view, batch, &op, nil); err != nil {
				return err
			}
		}
		batch.Put([]byte(mbPublicMarker), []byte(nonce))
		return nil
	}, &nonce)
}

func mbRebuildKeys(view prefixIterator, scan *util.Range) ([][]byte, error) {
	iter := view.NewIterator(scan, nil)
	defer iter.Release()
	page := make([][]byte, 0, mbPublicPageSize)
	for len(page) < mbPublicPageSize && iter.Next() {
		page = append(page, bytes.Clone(iter.Key()))
	}
	return page, iter.Error()
}

func (idx *mbPublicIndex) rebuildTurn(ctx context.Context, generation uint64, stage func(mbPublicView, *leveldb.Batch) error, marker *string) error {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// A dirty transition fences publication without throwing away the
	// remaining scan. Overflow needs one new snapshot after this pass.
	if marker != nil && generation != idx.generation {
		return errMBGenerationChanged
	}
	err := idx.tryRevision(ctx, stage)
	if errors.Is(err, errMBRevisionChanged) {
		// Three optimistic attempts, then one fresh page under the engine's
		// write lock. A hot topic cannot keep this cursor or marker stalled.
		err = idx.commitPublicPage(ctx, stage)
	}
	if err == nil && marker != nil {
		clear(idx.pending)
		idx.fullSweep = false
		idx.ready.Store(marker)
	}
	return err
}

func (idx *mbPublicIndex) commitPublicPage(ctx context.Context, stage func(mbPublicView, *leveldb.Batch) error) error {
	return idx.store.CommitDerivedPage(mbTopic, func() (*leveldb.Batch, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return idx.publicBatch(stage)
	})
}

func (idx *mbPublicIndex) publicBatch(stage func(mbPublicView, *leveldb.Batch) error) (*leveldb.Batch, error) {
	view, err := idx.snapshot()
	if err != nil {
		return nil, err
	}
	defer view.Release()
	batch := new(leveldb.Batch)
	return batch, stage(view, batch)
}

func (idx *mbPublicIndex) tryRevision(ctx context.Context, stage func(mbPublicView, *leveldb.Batch) error) error {
	for attempt := range mbRevisionAttempts {
		if attempt != 0 {
			if err := mbRebuildPause(ctx, time.Millisecond<<uint(attempt-1)); err != nil {
				return err
			}
		}
		revision, err := idx.store.CaptureTopicRevision(mbTopic)
		if err != nil {
			return err
		}
		batch, err := idx.publicBatch(stage)
		if err != nil {
			return err
		}
		if batch.Len() == 0 {
			return nil
		}
		ok, err := idx.store.CommitIfRevision(mbTopic, revision, batch)
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
	}
	return errMBRevisionChanged
}

func reconcilePublicKey(view mbPublicView, batch *leveldb.Batch, prefix string, key []byte) (bool, error) {
	var op *transaction.Outpoint
	var ok bool
	if prefix == mbPublicPrefix {
		op, ok = publicOutpoint(key)
	} else {
		op, ok = decodeItemKeyOutpoint(key, prefix)
		if ok && prefix == mbPublicReverse {
			ok = bytes.Equal(key, itemKey(prefix, &op.Txid, op.Index))
		}
	}
	if !ok {
		if prefix != mbItemPrefix {
			batch.Delete(key)
		}
		return false, nil
	}
	if prefix != mbPublicPrefix {
		key = nil
	}
	return reconcilePublicOutpoint(view, batch, op, key)
}

func reconcilePublicOutpoint(view mbPublicView, batch *leveldb.Batch, op *transaction.Outpoint, forward []byte) (bool, error) {
	canonical, host, err := publicAdvertOrigin(view, op)
	malformed := errors.Is(err, errMBMalformedItem)
	if err != nil && !malformed {
		return false, err
	}
	if forward != nil && !bytes.Equal(forward, canonical) {
		batch.Delete(forward)
	}
	return malformed, stagePublicPair(view, batch, op, canonical, host)
}
