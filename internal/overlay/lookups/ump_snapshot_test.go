package lookups

import (
	"context"
	"errors"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/iterator"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

type interceptUMPSnapshot struct {
	*leveldb.Snapshot
	afterFirst func()
	get        func([]byte, *opt.ReadOptions) ([]byte, error)
}

func (s interceptUMPSnapshot) Get(key []byte, opts *opt.ReadOptions) ([]byte, error) {
	if s.get != nil {
		return s.get(key, opts)
	}
	return s.Snapshot.Get(key, opts)
}

func (s interceptUMPSnapshot) NewIterator(r *util.Range, opts *opt.ReadOptions) iterator.Iterator {
	return &interceptUMPIterator{Iterator: s.Snapshot.NewIterator(r, opts), afterFirst: s.afterFirst}
}

type interceptUMPIterator struct {
	iterator.Iterator
	afterFirst func()
}

func (i *interceptUMPIterator) Next() bool {
	more := i.Iterator.Next()
	if more && i.afterFirst != nil {
		i.afterFirst()
		i.afterFirst = nil
	}
	return more
}

func TestCompleteLookupUMPSnapshotDuringAdmitAndSpend(t *testing.T) {
	s := newUMPLookup(t)
	row := umpCompleteRow
	before := umpCompleteFixture(t, s, 1, 0, row)
	snapshot, err := s.db.GetSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Release()
	churn := make(chan struct{})
	finished := make(chan error, 1)
	go func() {
		<-churn
		op := transaction.Outpoint{Txid: chainhash.Hash{2}}
		batch := new(leveldb.Batch)
		batch.Put(itemKey(umpItemPrefix, &op.Txid, 0), []byte(row))
		batch.Put(umpHashKey(umpPresentationPrefix, "abcd", &op.Txid, 0), nil)
		if err := s.db.Write(batch, nil); err != nil {
			finished <- err
			return
		}
		finished <- s.removeOutpoint(&before.Txid, before.Index)
	}()
	view := interceptUMPSnapshot{Snapshot: snapshot, afterFirst: func() {
		close(churn)
		if err := <-finished; err != nil {
			t.Fatal(err)
		}
	}}
	selector := umpSelection{prefix: umpPresentationPrefix, hash: "abcd"}
	got, err := s.selectUMPSnapshot(context.Background(), view, selector)
	if err != nil || len(got) != 1 || *got[0].Outpoint != *before {
		t.Fatalf("scan missed its snapshot match: %v %v", got, err)
	}

	fault := errors.New("backing read failed")
	view.afterFirst = nil
	view.get = func([]byte, *opt.ReadOptions) ([]byte, error) { return nil, fault }
	if got, err := s.selectUMPSnapshot(context.Background(), view, selector); !errors.Is(err, fault) || len(got) != 0 {
		t.Fatalf("backing read error suppressed: %v %v", got, err)
	}
}
