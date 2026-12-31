package storage

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

func TestDeleteTopicRefusesAnnotatedTopics(t *testing.T) {
	for _, name := range []string{"batch", "spend"} {
		t.Run(name, func(t *testing.T) {
			store, db := newStore(t)
			topic := "tm_annotated_" + name
			txid := makeHash(0x33)
			ctx := t.Context()
			require.NoError(t, store.InsertOutputs(ctx, topic, txid, []uint32{0}, nil, nil, nil))
			point := &transaction.Outpoint{Txid: *txid, Index: 0}
			require.NoError(t, db.Put(consumerKey(topic, point, makeOutpoint(0x34, 0)), nil, nil))
			prefix := "test_delete_" + name + ":"
			require.NoError(t, db.Put([]byte(prefix+"evidence"), []byte{1}, nil))
			t.Cleanup(func() { forgetTestAnnotators(topic) })
			if name == "batch" {
				RegisterBatchAnnotator(topic, prefix, func(chainhash.Hash, uint32, []byte) ([]KV, error) {
					return nil, nil
				})
			} else {
				RegisterSpendAnnotator(topic, prefix, func(Reader, *transaction.Outpoint) ([]KV, error) {
					return nil, nil
				})
			}
			snapshot := func() map[string]string {
				it := db.NewIterator(nil, nil)
				defer it.Release()
				rows := make(map[string]string)
				for it.Next() {
					rows[string(it.Key())] = string(it.Value())
				}
				require.NoError(t, it.Error())
				return rows
			}
			before := snapshot()
			err := store.DeleteTopic(ctx, topic)
			require.Equal(t, before, snapshot())
			require.EqualError(t, err, "storage: cannot delete a topic with registered annotations")
		})
	}
}

func TestDeleteTopicPrunesMalformedOwedKey(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "overlay")
	db, err := leveldb.OpenFile(path, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	malformed := []byte(owedPrefix + topicA + ":bad-txid")
	require.NoError(t, db.Put(malformed, nil, nil))
	store := New(db)
	require.NoError(t, store.InsertOutputs(ctx, topicA, makeHash(0x21), nil, nil, nil, nil))
	sibling, siblingTx := topicA+":sibling", makeHash(0x22)
	require.NoError(t, store.InsertOutputs(ctx, sibling, siblingTx, nil, nil, nil, nil))
	require.NoError(t, store.DeleteTopic(ctx, topicA))
	exists, err := db.Has(malformed, nil)
	require.NoError(t, err)
	require.False(t, exists)
	require.Equal(t, 0, store.OwedCount(topicA))
	require.NoError(t, db.Close())

	reopened, err := leveldb.OpenFile(path, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	reloaded := New(reopened)
	pairs, err := reloaded.OwedPairs(ctx)
	require.NoError(t, err)
	require.Equal(t, []OwedPair{{Topic: sibling, Txid: *siblingTx}}, pairs)
	require.Equal(t, len(pairs), reloaded.OwedCount())
	require.Equal(t, store.OwedCount(topicA), reloaded.OwedCount(topicA))
	require.Equal(t, store.OwedCount(sibling), reloaded.OwedCount(sibling))
}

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
	if err := db.Put(protectedKey(topicA, outpoint), nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.Put(publicScoreKey(topicA, 1, outpoint), nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteTopic(context.Background(), topicA); err != nil {
		t.Fatal(err)
	}
	for _, prefix := range []string{
		prefixConsumer, prefixApplied, prefixTopicIndex, prefixMerkleIndex,
		prefixProtected, prefixPublicScore,
	} {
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

func TestDeleteTopicUsesOutpointFromKey(t *testing.T) {
	store, db := newStore(t)
	txidA := makeHash(0x61)
	txidB := makeHash(0x62)
	if err := store.InsertOutputs(context.Background(), topicA, txidA, []uint32{0}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertOutputs(context.Background(), topicA, txidB, []uint32{0}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	outpointA := &transaction.Outpoint{Txid: *txidA, Index: 0}
	outpointB := &transaction.Outpoint{Txid: *txidB, Index: 0}
	valueB, err := db.Get(outputKey(topicA, outpointB), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteOutput(context.Background(), outpointB, topicA); err != nil {
		t.Fatal(err)
	}
	if err := db.Put(outputKey(topicA, outpointA), valueB, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteTopic(context.Background(), topicA); err != nil {
		t.Fatalf("delete mismatched record: %v", err)
	}
	assertNoTopicPrefix(t, db, []byte(prefixOutput+topicA+":"))
}

func TestDeleteTopicUndecodableRecordTerminates(t *testing.T) {
	store, db := newStore(t)
	outpoint := makeOutpoint(0x71, 0)
	if err := db.Put(outputKey(topicA, outpoint), []byte("{"), nil); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteTopic(context.Background(), topicA); err == nil {
		t.Fatal("delete undecodable record succeeded, want fixed failure")
	}
}

func TestDeleteTopicPageWithoutProgressReturnsFixedError(t *testing.T) {
	store, db := newStore(t)
	txid := makeHash(0xab)
	outpoint := &transaction.Outpoint{Txid: *txid, Index: 0}
	if err := store.InsertOutputs(context.Background(), topicA, txid, []uint32{0}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	canonical := outputKey(topicA, outpoint)
	value, err := db.Get(canonical, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Delete(canonical, nil); err != nil {
		t.Fatal(err)
	}
	nonCanonical := []byte(prefixOutput + topicA + ":" + strings.ToUpper(txid.String()) + ":0")
	if err := db.Put(nonCanonical, value, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteTopic(context.Background(), topicA); !errors.Is(err, errDeleteTopicNoProgress) {
		t.Fatalf("delete error=%v, want fixed no-progress error", err)
	}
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
