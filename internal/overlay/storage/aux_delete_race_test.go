package storage

import (
	"errors"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb/util"
)

func TestAuxiliaryOutputRewritesCannotResurrectConcurrentDelete(t *testing.T) {
	t.Run("consumed by", func(t *testing.T) {
		store, db := newStore(t)
		op := seedAuxRaceOutput(t, store)
		consumer := &transaction.Outpoint{Txid: *makeHash(0x72), Index: 1}
		assertConcurrentDeleteWins(t, store, op, func() error {
			return store.UpdateConsumedBy(ctxBg(), op, topicA, []*transaction.Outpoint{consumer})
		})
		iter := db.NewIterator(util.BytesPrefix(consumerPrefix(topicA, op)), nil)
		defer iter.Release()
		if iter.Next() {
			t.Fatalf("stale cons3 key remains after concurrent delete: %q", iter.Key())
		}
		if err := iter.Error(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("block height", func(t *testing.T) {
		store, _ := newStore(t)
		op := seedAuxRaceOutput(t, store)
		assertConcurrentDeleteWins(t, store, op, func() error {
			return store.UpdateOutputBlockHeight(ctxBg(), op, topicA, 42, 3)
		})
	})
	t.Run("merkle root", func(t *testing.T) {
		store, db := newStore(t)
		op := seedAuxRaceOutput(t, store)
		rec, err := store.loadRecord(op, &[]string{topicA}[0])
		if err != nil {
			t.Fatal(err)
		}
		root := chainhash.Hash{1}
		rec.BlockHeight = 42
		rec.MerkleRoot = &root
		body, err := encodeRecord(rec)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Put(outputKey(topicA, op), body, nil); err != nil {
			t.Fatal(err)
		}
		assertConcurrentDeleteWins(t, store, op, func() error {
			return store.ReconcileMerkleRoot(ctxBg(), topicA, 42, &root)
		})
	})
}

func seedAuxRaceOutput(t *testing.T, store *Storage) *transaction.Outpoint {
	t.Helper()
	mustRebuild(t, store, topicA)
	beef, tx := sizedBeef(t, 1, 1)
	if err := store.InsertOutputs(ctxBg(), topicA, tx.TxID(), []uint32{0}, nil, beef, nil); err != nil {
		t.Fatal(err)
	}
	return &transaction.Outpoint{Txid: *tx.TxID(), Index: 0}
}

func assertConcurrentDeleteWins(t *testing.T, store *Storage, op *transaction.Outpoint, rewrite func() error) {
	t.Helper()
	auxReady := make(chan struct{})
	allowAux := make(chan struct{})
	store.beforeAuxWriteHook = func() {
		close(auxReady)
		<-allowAux
	}
	auxDone := make(chan error, 1)
	go func() { auxDone <- rewrite() }()
	<-auxReady
	deleteDone := make(chan error, 1)
	go func() { deleteDone <- store.DeleteOutput(ctxBg(), op, topicA) }()
	deleteFinished := false
	var deleteErr error
	select {
	case deleteErr = <-deleteDone:
		deleteFinished = true
		// Without insertMu on the auxiliary rewrite, delete can land first and
		// the paused rewrite then recreates the primary output record.
	case <-time.After(100 * time.Millisecond):
		// With the lock, delete is waiting behind the paused rewrite.
	}
	close(allowAux)
	if err := <-auxDone; err != nil {
		t.Fatalf("auxiliary rewrite: %v", err)
	}
	if !deleteFinished {
		deleteErr = <-deleteDone
	}
	if deleteErr != nil {
		t.Fatalf("delete: %v", deleteErr)
	}
	if _, err := store.FindOutput(ctxBg(), op, &[]string{topicA}[0], nil, false); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("deleted output was resurrected: %v", err)
	}
	live := mustTopicSize(t, store, topicA)
	rebuilt := mustRebuild(t, store, topicA)
	if live != rebuilt || live != (TopicSize{}) {
		t.Fatalf("live size %+v, rebuilt %+v; want both zero", live, rebuilt)
	}
}
