package storage

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

func TestTopicSequencePaths(t *testing.T) {
	for _, method := range []string{
		"InsertOutputs", "DeleteOutput/clearConsumers", "MarkUTXOsAsSpent", "UpdateConsumedBy",
		"UnionConsumedBy", "UpdateTransactionBEEF", "UpdateOutputBlockHeight", "ReconcileMerkleRoot", "DeleteTopic", "MakeOutputsPublic",
	} {
		t.Run(method, func(t *testing.T) {
			ctx := t.Context()
			store, db := newStore(t)
			beef, tx := sizedBeef(t, 31, 2)
			txid := tx.TxID()
			parent := &transaction.Outpoint{Txid: *txid}
			child := &transaction.Outpoint{Txid: *txid, Index: 1}
			root := makeHash(0x31)
			insert := func(topic string, vouts ...uint32) {
				require.NoError(t, store.InsertOutputs(ctx, topic, txid, vouts, nil, beef, nil))
			}
			const unrelated = "tm_unrelated"
			require.NoError(t, store.InsertOutputs(ctx, unrelated, makeHash(0x42), []uint32{0}, nil, nil, nil))
			insert(topicB, 0)
			if method != "InsertOutputs" {
				insert(topicA, 0, 1)
			}
			if method == "MakeOutputsPublic" {
				// Seed an existing first-seen protection marker for this output.
				require.NoError(t, db.Put(protectedKey(topicA, parent), nil, nil))
			}
			if method == "ReconcileMerkleRoot" {
				rec, err := store.loadRecord(parent, new(topicA))
				require.NoError(t, err)
				rec.MerkleRoot = root
				body, err := encodeRecord(rec)
				require.NoError(t, err)
				require.NoError(t, db.Put(outputKey(topicA, parent), body, nil))
			}
			sequence := func(topic string) uint64 {
				seq, err := store.TopicSequence(topic)
				require.NoError(t, err)
				return seq
			}
			a, b, unrelatedSeq := sequence(topicA), sequence(topicB), sequence(unrelated)
			switch method {
			case "InsertOutputs":
				insert(topicA, 0, 0)
			case "DeleteOutput/clearConsumers":
				require.NoError(t, store.UpdateConsumedBy(ctx, parent, topicA, []*transaction.Outpoint{child}))
				a, b = sequence(topicA), sequence(topicB)
				require.NoError(t, store.DeleteOutput(ctx, parent, topicA))
				require.False(t, hasStorageKey(t, db, consumerKey(topicA, parent, child)))
			case "MarkUTXOsAsSpent":
				require.NoError(t, store.MarkUTXOsAsSpent(ctx, []*transaction.Outpoint{parent}, topicA, makeHash(0x33)))
			case "UpdateConsumedBy":
				require.NoError(t, store.UpdateConsumedBy(ctx, parent, topicA, []*transaction.Outpoint{child}))
			case "UnionConsumedBy":
				require.NoError(t, store.UnionConsumedBy(ctx, parent, topicA, []*transaction.Outpoint{child}))
			case "UpdateTransactionBEEF":
				require.NoError(t, store.UpdateTransactionBEEF(ctx, txid, nil))
			case "UpdateOutputBlockHeight":
				require.NoError(t, store.UpdateOutputBlockHeight(ctx, parent, topicA, 1, 1))
			case "ReconcileMerkleRoot":
				require.NoError(t, store.ReconcileMerkleRoot(ctx, topicA, 0, root))
			case "DeleteTopic":
				require.NoError(t, store.DeleteTopic(ctx, topicA))
			case "MakeOutputsPublic":
				require.NoError(t, store.MakeOutputsPublic(ctx, topicA, []*transaction.Outpoint{parent}))
				require.False(t, hasStorageKey(t, db, protectedKey(topicA, parent)))
			}
			require.Greater(t, sequence(topicA), a)
			require.Greater(t, sequence(topicB), b)
			require.Equal(t, unrelatedSeq, sequence(unrelated))
		})
	}
}

func hasStorageKey(t *testing.T, db *leveldb.DB, key []byte) bool {
	t.Helper()
	exists, err := db.Has(key, nil)
	require.NoError(t, err)
	return exists
}

func TestAnnotationPrefixAndAvailability(t *testing.T) {
	const topic, prefix = "tm_test_annotation", "test_annotation:"
	t.Cleanup(func() { forgetTestAnnotators(topic) })
	badKey := false
	calls := 0
	RegisterBatchAnnotator(topic, prefix, func(_ chainhash.Hash, _ uint32, lock []byte) ([]KV, error) {
		require.NotNil(t, lock)
		calls++
		if badKey {
			return []KV{{Key: []byte(prefixOutput + "out-of-bounds")}}, nil
		}
		return []KV{{Key: []byte(prefix + "row"), Value: []byte{byte(calls)}}}, nil
	})
	store, db := newStore(t)
	beef, tx := sizedBeef(t, 34, 1)
	ctx, txid := t.Context(), tx.TxID()
	vouts := []uint32{0, 0}
	require.Error(t, store.InsertOutputs(ctx, topic, txid, vouts, nil, nil, nil))
	require.Error(t, store.InsertOutputs(ctx, topic, makeHash(0xee), vouts, nil, beef, nil))
	require.Error(t, store.InsertOutputs(ctx, topic, txid, []uint32{1}, nil, beef, nil))
	require.Zero(t, calls)
	require.Panics(t, func() {
		RegisterBatchAnnotator(topic, prefix, func(chainhash.Hash, uint32, []byte) ([]KV, error) { return nil, nil })
	})
	require.Panics(t, func() {
		RegisterSpendAnnotator(topic, prefixOutput, func(Reader, *transaction.Outpoint) ([]KV, error) { return nil, nil })
	})
	RegisterSpendAnnotator(topic, prefix, func(Reader, *transaction.Outpoint) ([]KV, error) {
		return []KV{{Key: []byte(prefixOutput + "out-of-bounds")}}, nil
	})
	require.Panics(t, func() {
		RegisterSpendAnnotator(topic, prefix, func(Reader, *transaction.Outpoint) ([]KV, error) { return nil, nil })
	})
	badKey = true
	require.ErrorContains(t, store.InsertOutputs(ctx, topic, txid, vouts, nil, beef, nil), "outside annotation prefix")
	require.False(t, hasStorageKey(t, db, appliedKey(topic, txid)))
	badKey, calls = false, 0
	require.NoError(t, store.InsertOutputs(ctx, topic, txid, vouts, nil, beef, nil))
	require.Equal(t, 1, calls)
	require.NoError(t, store.InsertAppliedTransaction(ctx, &overlay.AppliedTransaction{Topic: topic, Txid: txid}))
	// Exercise first-seen filtering on an existing primary without an applied fence.
	require.NoError(t, db.Delete(appliedKey(topic, txid), nil))
	require.NoError(t, store.InsertOutputs(ctx, topic, txid, vouts, nil, beef, nil))
	require.Equal(t, 2, calls)
	value, err := db.Get([]byte(prefix+"row"), nil)
	require.NoError(t, err)
	require.Equal(t, []byte{1}, value)
	op := &transaction.Outpoint{Txid: *txid}
	require.ErrorContains(t, store.MarkUTXOsAsSpent(ctx, []*transaction.Outpoint{op}, topic, makeHash(0x25)), "outside annotation prefix")
	rec, err := store.loadRecord(op, new(topic))
	require.NoError(t, err)
	require.False(t, rec.Spent)
}

func TestConditionalAnnotationCommit(t *testing.T) {
	const topic, batchPrefix, spendPrefix = "tm_test_commit", "test_commit_batch:", "test_commit_spend:"
	t.Cleanup(func() { forgetTestAnnotators(topic) })
	RegisterBatchAnnotator(topic, batchPrefix, func(chainhash.Hash, uint32, []byte) ([]KV, error) { return nil, nil })
	RegisterSpendAnnotator(topic, spendPrefix, func(Reader, *transaction.Outpoint) ([]KV, error) { return nil, nil })
	store, db := newStore(t)
	ctx := t.Context()
	capture := func() TopicRevision {
		rev, err := store.CaptureTopicRevision(topic)
		require.NoError(t, err)
		return rev
	}
	key := []byte(batchPrefix + "row")
	batch := new(leveldb.Batch)
	batch.Put(key, []byte("first"))
	batch.Delete([]byte(spendPrefix + "row"))
	ok, err := store.CommitIfRevision(topic, capture(), batch)
	require.NoError(t, err)
	require.True(t, ok)
	seq, err := store.TopicSequence(topic)
	require.NoError(t, err)
	require.Zero(t, seq)
	batch.Reset()
	batch.Put(key, []byte("overwrite"))
	beef, tx := sizedBeef(t, 45, 1)
	txid := tx.TxID()
	op := &transaction.Outpoint{Txid: *txid}
	for _, mutate := range []func() error{
		func() error { return store.InsertOutputs(ctx, topic, txid, []uint32{0}, nil, beef, nil) },
		func() error { return store.MarkUTXOsAsSpent(ctx, []*transaction.Outpoint{op}, topic, makeHash(0x32)) },
		func() error { return store.UpdateTransactionBEEF(ctx, txid, nil) },
	} {
		rev := capture()
		require.NoError(t, mutate())
		ok, err := store.CommitIfRevision(topic, rev, batch)
		require.NoError(t, err)
		require.False(t, ok)
	}
	batch.Delete(outputKey(topic, op))
	ok, err = store.CommitIfRevision(topic, capture(), batch)
	require.Error(t, err)
	require.False(t, ok)
	require.True(t, hasStorageKey(t, db, outputKey(topic, op)))
	value, err := db.Get(key, nil)
	require.NoError(t, err)
	require.Equal(t, "first", string(value))
}

func TestConditionalAnnotationCommitAfterRepair(t *testing.T) {
	const topic, prefix = "tm_test_commit_repair", "test_commit_repair:"
	t.Cleanup(func() { forgetTestAnnotators(topic) })
	RegisterBatchAnnotator(topic, prefix, func(chainhash.Hash, uint32, []byte) ([]KV, error) { return nil, nil })
	for _, name := range []string{"repeated-draw", "exhaustion", "other-topic"} {
		t.Run(name, func(t *testing.T) {
			store, db := newStore(t)
			ctx := t.Context()
			beef, tx := sizedBeef(t, 46, 1)
			txid := tx.TxID()
			op := &transaction.Outpoint{Txid: *txid}
			require.NoError(t, store.InsertOutputs(ctx, topic, txid, []uint32{0}, nil, beef, nil))
			updateHeight := func(height uint32) {
				require.NoError(t, store.UpdateOutputBlockHeight(ctx, op, topic, height, 1))
			}
			corrupt := func(topic string) {
				require.NoError(t, db.Put([]byte(prefixTopicSequence+topic), []byte{1}, nil))
			}
			setDraw := func(draw uint64) {
				store.SetTopicSequenceRandomForTest(bytes.NewReader(bytes.Repeat(binary.BigEndian.AppendUint64(nil, draw), 2)))
			}
			checkStale := func(mutate func()) {
				captured, err := store.CaptureTopicRevision(topic)
				require.NoError(t, err)
				repairs := store.TopicSequenceRepairs()
				mutate()
				current, err := store.TopicSequence(topic)
				require.NoError(t, err)
				require.Equal(t, captured.seq, current)
				require.Equal(t, repairs+1, store.TopicSequenceRepairs())

				key := []byte(prefix + "stale")
				batch := new(leveldb.Batch)
				batch.Put(key, nil)
				committed, err := store.CommitIfRevision(topic, captured, batch)
				require.NoError(t, err)
				require.False(t, hasStorageKey(t, db, key), "stale batch wrote an annotation (committed=%t)", committed)
				require.False(t, committed)
			}

			switch name {
			case "repeated-draw":
				setDraw(7)
				corrupt(topic)
				updateHeight(1)
				checkStale(func() {
					corrupt(topic)
					updateHeight(2)
				})
			case "exhaustion":
				setDraw(math.MaxUint64 - 1)
				key := []byte(prefixTopicSequence + topic)
				require.NoError(t, db.Put(key, binary.BigEndian.AppendUint64(nil, math.MaxUint64), nil))
				checkStale(func() {
					updateHeight(1)
					updateHeight(2)
				})
			case "other-topic":
				setDraw(7)
				checkStale(func() {
					corrupt(topicB)
					require.NoError(t, store.InsertOutputs(ctx, topicB, makeHash(0x47), []uint32{0}, nil, nil, nil))
				})
			}
		})
	}
}

func TestMalformedTopicSequence(t *testing.T) {
	const topic, prefix = "tm_test_malformed_sequence", "test_malformed_sequence:"
	t.Cleanup(func() { forgetTestAnnotators(topic) })
	RegisterBatchAnnotator(topic, prefix, func(chainhash.Hash, uint32, []byte) ([]KV, error) { return nil, nil })
	store, db := newStore(t)
	rev, err := store.CaptureTopicRevision(topic)
	require.NoError(t, err)
	require.NoError(t, db.Put([]byte(prefixTopicSequence+topic), []byte{0x01}, nil))
	key := []byte(prefix + "row")
	batch := new(leveldb.Batch)
	batch.Put(key, nil)
	committed, err := store.CommitIfRevision(topic, rev, batch)
	require.False(t, committed)
	require.NoError(t, err)
	require.False(t, hasStorageKey(t, db, key))
	_, err = store.TopicSequence(topic)
	require.ErrorIs(t, err, ErrMalformedTopicSequence)
	_, err = store.CaptureTopicRevision(topic)
	require.ErrorIs(t, err, ErrMalformedTopicSequence)
}

func TestLightOutputState(t *testing.T) {
	store, db := newStore(t)
	beef, tx := sizedBeef(t, 37, 1)
	ctx, txid := t.Context(), tx.TxID()
	op := &transaction.Outpoint{Txid: *txid}
	check := func(want OutputState) {
		state, err := store.OutputState(topicA, op)
		require.NoError(t, err)
		require.Equal(t, want, state)
	}
	check(OutputAbsent)
	require.NoError(t, store.InsertOutputs(ctx, topicA, txid, []uint32{0}, nil, beef, nil))
	require.NoError(t, db.Delete(beefKey(txid), nil))
	check(OutputLive)
	require.NoError(t, store.MarkUTXOsAsSpent(ctx, []*transaction.Outpoint{op}, topicA, makeHash(0x30)))
	check(OutputSpent)
	for _, body := range []string{
		"{", "null", `{"topic":"wrong","txid":"` + txid.String() + `"}`,
		`{"topic":"` + topicA + `","txid":"` + txid.String() + `"}`,
		`{"topic":"` + topicA + `","txid":"` + txid.String() + `","index":null}`,
		`{"topic":"` + topicA + `","txid":"` + txid.String() + `","index":1}`,
	} {
		t.Run(body, func(t *testing.T) {
			require.NoError(t, db.Put(outputKey(topicA, op), []byte(body), nil))
			state, err := store.OutputState(topicA, op)
			require.Equal(t, OutputUnknown, state)
			require.ErrorIs(t, err, ErrUnreadableOutput)
		})
	}
}

func forgetTestAnnotators(topic string) {
	batchAnnotators.mu.Lock()
	delete(batchAnnotators.byTopic, topic)
	batchAnnotators.mu.Unlock()
	spendAnnotators.mu.Lock()
	delete(spendAnnotators.byTopic, topic)
	spendAnnotators.mu.Unlock()
}
