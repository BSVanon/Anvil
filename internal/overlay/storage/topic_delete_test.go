package storage

import (
	"context"
	"fmt"
	"testing"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

func TestDeleteTopicBoundsConsumerBatches(t *testing.T) {
	store, db := newStore(t)
	txid := makeHash(0x31)
	if err := store.InsertOutputs(context.Background(), topicA, txid, []uint32{0}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	outpoint := &transaction.Outpoint{Txid: *txid, Index: 0}
	setup := new(leveldb.Batch)
	for i := 0; i < deleteTopicBatchMax+1; i++ {
		setup.Put(consumerKey(topicA, outpoint, makeOutpoint(0x32, uint32(i))), nil)
		if setup.Len() == deleteTopicBatchMax {
			if err := db.Write(setup, nil); err != nil {
				t.Fatal(err)
			}
			setup.Reset()
		}
	}
	if setup.Len() != 0 {
		if err := db.Write(setup, nil); err != nil {
			t.Fatal(err)
		}
	}
	var writes []int
	err := store.deleteTopic(context.Background(), topicA, func(batch *leveldb.Batch) error {
		if len(writes) == 0 {
			if _, err := db.Get(outputKey(topicA, outpoint), nil); err != nil {
				return fmt.Errorf("primary deleted before consumers: %w", err)
			}
		}
		writes = append(writes, batch.Len())
		if batch.Len() > deleteTopicBatchMax {
			return fmt.Errorf("oversized prune batch: %d", batch.Len())
		}
		return db.Write(batch, nil)
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(writes) < 2 || writes[0] != deleteTopicBatchMax || writes[1] != 1 {
		t.Fatalf("consumer deletion writes = %v", writes)
	}
	if _, err := store.FindOutput(context.Background(), outpoint, &[]string{topicA}[0], nil, false); err != engine.ErrNotFound {
		t.Fatalf("pruned output lookup = %v", err)
	}
	assertNoTopicPrefix(t, db, consumerPrefix(topicA, outpoint))
}

func TestDeleteTopicRerunSweepsInterruptedPruneOrphans(t *testing.T) {
	store, db := newStore(t)
	txid := makeHash(0x41)
	if err := store.InsertOutputs(context.Background(), topicA, txid, []uint32{0}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	outpoint := &transaction.Outpoint{Txid: *txid, Index: 0}
	if err := db.Put(consumerKey(topicA, outpoint, makeOutpoint(0x42, 0)), nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertAppliedTransaction(context.Background(), &overlay.AppliedTransaction{Topic: topicA, Txid: txid}); err != nil {
		t.Fatal(err)
	}
	if err := db.Delete(outputKey(topicA, outpoint), nil); err != nil {
		t.Fatal(err)
	}
	if err := db.Delete(txidIndexKey(txid, topicA, 0), nil); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteTopic(context.Background(), topicA); err != nil {
		t.Fatal(err)
	}
	for _, prefix := range []string{prefixConsumer, prefixApplied, prefixTopicIndex, prefixMerkleIndex} {
		assertNoTopicPrefix(t, db, []byte(prefix+topicA+":"))
	}
	exists, err := store.DoesAppliedTransactionExist(context.Background(), &overlay.AppliedTransaction{Topic: topicA, Txid: txid})
	if err != nil || exists {
		t.Fatalf("applied sentinel after prune = %t, %v", exists, err)
	}
}

func TestDeleteTopicPagesAllPrimaryRecords(t *testing.T) {
	store, db := newStore(t)
	txid := makeHash(0x51)
	outputs := make([]uint32, deleteTopicPageSize+1)
	for i := range outputs {
		outputs[i] = uint32(i)
	}
	if err := store.InsertOutputs(context.Background(), topicA, txid, outputs, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteTopic(context.Background(), topicA); err != nil {
		t.Fatal(err)
	}
	assertNoTopicPrefix(t, db, []byte(prefixOutput+topicA+":"))
}

func assertNoTopicPrefix(t *testing.T, db *leveldb.DB, prefix []byte) {
	t.Helper()
	iter := db.NewIterator(util.BytesPrefix(prefix), nil)
	defer iter.Release()
	if iter.First() {
		t.Fatalf("key remains under %q: %q", prefix, iter.Key())
	}
	if err := iter.Error(); err != nil {
		t.Fatal(err)
	}
}
