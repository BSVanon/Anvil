package lookup

import (
	"bytes"
	"context"

	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// ReindexItem is one stored output to reconstruct. AdmissionTime is already in
// whole UTC Unix seconds; nil preserves an absent time.
type ReindexItem struct {
	Transaction   *transaction.Transaction
	Vout          uint32
	AdmissionTime *int64
}

// ReindexIterator streams stored outputs without requiring the service to
// retain the source corpus in memory.
type ReindexIterator interface {
	Next(ctx context.Context) (item ReindexItem, ok bool, err error)
}

// Reindex clears this namespace and rebuilds it through the same capture and
// record path used by live admission. Given admission times are never changed.
func (s *LookupService) Reindex(ctx context.Context, source ReindexIterator) error {
	if source == nil {
		return errBadEvent
	}
	if err := s.db.Delete(s.completeKey, &opt.WriteOptions{Sync: true}); err != nil && !isNotFound(err) {
		return err
	}
	if err := s.clear(ctx); err != nil {
		return err
	}
	covered := true
	for {
		item, ok, err := source.Next(ctx)
		if err != nil {
			return err
		}
		if !ok {
			if report, ok := source.(interface{ Skipped() int }); ok && report.Skipped() != 0 {
				covered = false
			}
			return s.finishReindex(ctx, covered)
		}
		if item.Transaction == nil || int(item.Vout) >= len(item.Transaction.Outputs) {
			return errBadEvent
		}
		captures, admitted, err := s.extractor.Extract(ctx, item.Transaction, item.Vout)
		if err != nil {
			return err
		}
		if !admitted {
			covered = false
			continue
		}
		if err := s.storeCaptures(item.Transaction.TxID(), item.Vout, captures, item.AdmissionTime); err != nil {
			return err
		}
	}
}

func (s *LookupService) clear(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failed {
		return errClearIncomplete
	}
	if err := s.db.Delete(s.usageKey, nil); err != nil {
		return err
	}
	fail := func(err error) error {
		s.failed = true
		return err
	}
	iter := s.db.NewIterator(util.BytesPrefix(s.namespace), nil)
	batch := new(leveldb.Batch)
	flush := func() error {
		if batch.Len() == 0 {
			return nil
		}
		if err := s.db.Write(batch, nil); err != nil {
			return err
		}
		batch.Reset()
		return nil
	}
	damage := s.damagePrefix()
	for iter.Next() {
		if err := ctx.Err(); err != nil {
			iter.Release()
			return fail(err)
		}
		key := iter.Key()
		if bytes.Equal(key, s.dirtyKey) || bytes.HasPrefix(key, s.pending) || bytes.HasPrefix(key, damage) {
			continue
		}
		batch.Delete(append([]byte(nil), key...))
		if batch.Len() == 4096 {
			if err := flush(); err != nil {
				iter.Release()
				return fail(err)
			}
		}
	}
	err := storage.WrapReadError(iter.Error())
	iter.Release()
	if err != nil {
		return fail(err)
	}
	if err := flush(); err != nil {
		return fail(err)
	}
	s.used = 0
	return nil
}

// SliceIterator adapts a slice for tests, migrations, and small offline jobs.
type SliceIterator struct {
	Items []ReindexItem
	next  int
}

func (s *SliceIterator) Next(ctx context.Context) (ReindexItem, bool, error) {
	if err := ctx.Err(); err != nil {
		return ReindexItem{}, false, err
	}
	if s == nil || s.next >= len(s.Items) {
		return ReindexItem{}, false, nil
	}
	item := s.Items[s.next]
	s.next++
	return item, true, nil
}
