package storage

import (
	"bytes"
	"errors"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

func TestDeleteLastTransactionOutputRemovesUnreferencedBEEF(t *testing.T) {
	store, db := newStore(t)
	mustRebuild(t, store, topicA)
	mustRebuild(t, store, topicB)
	beef, tx := sizedBeef(t, 1, 1)
	consumed := &transaction.Outpoint{Txid: *makeHash(0x41), Index: 2}
	ancillary := makeHash(0x42)
	for _, topic := range []string{topicA, topicB} {
		if err := store.InsertOutputs(ctxBg(), topic, tx.TxID(), []uint32{0}, []*transaction.Outpoint{consumed}, beef, []*chainhash.Hash{ancillary}); err != nil {
			t.Fatal(err)
		}
	}
	charged := mustTopicSize(t, store, topicA).Bytes
	if charged == 0 || mustTopicSize(t, store, topicB).Bytes != charged {
		t.Fatalf("unexpected initial charges: a=%+v b=%+v", mustTopicSize(t, store, topicA), mustTopicSize(t, store, topicB))
	}
	op := &transaction.Outpoint{Txid: *tx.TxID(), Index: 0}
	if err := store.DeleteOutput(ctxBg(), op, topicA); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Get(beefKey(tx.TxID()), nil); err != nil {
		t.Fatalf("shared BEEF removed while another topic references it: %v", err)
	}
	if got := mustTopicSize(t, store, topicA); got != (TopicSize{}) {
		t.Fatalf("topic A charge after delete = %+v", got)
	}
	if rebuilt := mustRebuild(t, store, topicA); rebuilt != (TopicSize{}) {
		t.Fatalf("topic A rebuild after delete = %+v", rebuilt)
	}
	if err := store.DeleteOutput(ctxBg(), op, topicB); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Get(beefKey(tx.TxID()), nil); !errors.Is(err, leveldb.ErrNotFound) {
		t.Fatalf("unreferenced BEEF remains after final delete: %v", err)
	}
	for name, key := range map[string][]byte{"txco3": txConsumedKey(tx.TxID()), "anci3": ancillaryKey(tx.TxID())} {
		if _, err := db.Get(key, nil); !errors.Is(err, leveldb.ErrNotFound) {
			t.Fatalf("orphaned %s remains after final delete: %v", name, err)
		}
	}
	if _, err := db.Get(gaspNodeSizeKey(tx.TxID()), nil); err != nil {
		t.Fatalf("shared gnsz3 metadata was removed: %v", err)
	}
	if got := mustTopicSize(t, store, topicB); got != (TopicSize{}) {
		t.Fatalf("topic B charge after delete = %+v, want zero (freed %d)", got, charged)
	}
	if rebuilt := mustRebuild(t, store, topicB); rebuilt != (TopicSize{}) {
		t.Fatalf("topic B rebuild after delete = %+v", rebuilt)
	}
	if err := store.UpdateTransactionBEEF(ctxBg(), tx.TxID(), beef); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Get(beefKey(tx.TxID()), nil); !errors.Is(err, leveldb.ErrNotFound) {
		t.Fatalf("proof update resurrected unreferenced BEEF: %v", err)
	}
	if got := mustTopicSize(t, store, topicB); got != (TopicSize{}) {
		t.Fatalf("proof update changed the empty topic size: %+v", got)
	}
}

type chargeBatchReplay struct{ outputPuts, beefPuts int }

func (r *chargeBatchReplay) Put(key, _ []byte) {
	if bytes.HasPrefix(key, []byte(prefixOutput)) {
		r.outputPuts++
	}
	if bytes.HasPrefix(key, []byte(prefixBEEF)) {
		r.beefPuts++
	}
}

func (*chargeBatchReplay) Delete([]byte) {}

type chargeCountingDB struct {
	database
	outputPuts int
	beefPuts   int
}

func (d *chargeCountingDB) Write(batch *leveldb.Batch, wo *opt.WriteOptions) error {
	replay := new(chargeBatchReplay)
	if err := batch.Replay(replay); err != nil {
		return err
	}
	d.outputPuts += replay.outputPuts
	d.beefPuts += replay.beefPuts
	return d.database.Write(batch, wo)
}

func TestRepeatedProofUpdateDoesNotRewriteFiftyOutputs(t *testing.T) {
	_, db := newStore(t)
	counter := &chargeCountingDB{database: db}
	store := newStorage(counter)
	mustRebuild(t, store, topicA)
	beef, tx := sizedBeef(t, 70, 50)
	vouts := make([]uint32, 50)
	for i := range vouts {
		vouts[i] = uint32(i)
	}
	if err := store.InsertOutputs(ctxBg(), topicA, tx.TxID(), vouts, nil, beef, nil); err != nil {
		t.Fatal(err)
	}
	upgraded, _ := sizedBeef(t, 71, 60)
	counter.outputPuts, counter.beefPuts = 0, 0
	if err := store.UpdateTransactionBEEF(ctxBg(), tx.TxID(), upgraded); err != nil {
		t.Fatal(err)
	}
	if counter.outputPuts != 50 || counter.beefPuts == 0 {
		t.Fatalf("first proof update wrote outputs=%d beef=%d", counter.outputPuts, counter.beefPuts)
	}
	counter.outputPuts, counter.beefPuts = 0, 0
	for range 49 {
		if err := store.UpdateTransactionBEEF(ctxBg(), tx.TxID(), upgraded); err != nil {
			t.Fatal(err)
		}
	}
	if counter.outputPuts != 0 || counter.beefPuts != 0 {
		t.Fatalf("unchanged proof updates wrote outputs=%d beef=%d", counter.outputPuts, counter.beefPuts)
	}
}

func TestUpdateTransactionBEEFDoesNotRewriteUncountedTopicRecords(t *testing.T) {
	_, db := newStore(t)
	counter := &chargeCountingDB{database: db}
	store := newStorage(counter)
	beef, tx := sizedBeef(t, 75, 2)
	if err := store.InsertOutputs(ctxBg(), topicA, tx.TxID(), []uint32{0, 1}, nil, beef, nil); err != nil {
		t.Fatal(err)
	}
	upgraded, _ := sizedBeef(t, 76, 4)
	counter.outputPuts, counter.beefPuts = 0, 0
	if err := store.UpdateTransactionBEEF(ctxBg(), tx.TxID(), upgraded); err != nil {
		t.Fatal(err)
	}
	if counter.outputPuts != 0 || counter.beefPuts == 0 {
		t.Fatalf("uncounted update wrote outputs=%d beef=%d", counter.outputPuts, counter.beefPuts)
	}
}

func TestUpdateTransactionBEEFSkipsUnreadableRecordAndRechargesOthers(t *testing.T) {
	store, db := newStore(t)
	mustRebuild(t, store, topicA)
	beef, tx := sizedBeef(t, 80, 3)
	if err := store.InsertOutputs(ctxBg(), topicA, tx.TxID(), []uint32{0, 1, 2}, nil, beef, nil); err != nil {
		t.Fatal(err)
	}
	bad := &transaction.Outpoint{Txid: *tx.TxID(), Index: 1}
	if err := db.Put(outputKey(topicA, bad), []byte("{"), nil); err != nil {
		t.Fatal(err)
	}
	upgraded, _ := sizedBeef(t, 81, 5)
	upgradedBytes, err := storableBeefBytes(upgraded)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateTransactionBEEF(ctxBg(), tx.TxID(), upgraded); err != nil {
		t.Fatal(err)
	}
	var charged uint64
	for _, vout := range []uint32{0, 2} {
		rec, err := store.loadRecord(&transaction.Outpoint{Txid: *tx.TxID(), Index: vout}, &[]string{topicA}[0])
		if err != nil || rec.Bytes == nil {
			t.Fatalf("readable record %d was not recharged: %+v, %v", vout, rec, err)
		}
		charged += *rec.Bytes
	}
	if charged != uint64(len(upgradedBytes)) {
		t.Fatalf("readable records charged %d, want %d", charged, len(upgradedBytes))
	}
	live := mustTopicSize(t, store, topicA)
	if rebuilt := mustRebuild(t, store, topicA); rebuilt != live {
		t.Fatalf("corrupt-record live size %+v != rebuilt %+v", live, rebuilt)
	}
}

func TestUpdateTransactionBEEFRechargesEveryReferencingTopic(t *testing.T) {
	store, _ := newStore(t)
	mustRebuild(t, store, topicA)
	mustRebuild(t, store, topicB)
	large, tx := sizedBeef(t, 1, 12)
	if err := store.InsertOutputs(ctxBg(), topicA, tx.TxID(), []uint32{0, 1, 2}, nil, large, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertOutputs(ctxBg(), topicB, tx.TxID(), []uint32{0}, nil, large, nil); err != nil {
		t.Fatal(err)
	}
	largeBytes, err := storableBeefBytes(large)
	if err != nil {
		t.Fatal(err)
	}
	if got := mustTopicSize(t, store, topicA); got.Outputs != 3 || got.Bytes < uint64(len(largeBytes)) {
		t.Fatalf("topic A initial charge=%+v, BEEF=%d", got, len(largeBytes))
	}
	if got := mustTopicSize(t, store, topicB); got.Outputs != 1 || got.Bytes != uint64(len(largeBytes)) {
		t.Fatalf("topic B initial charge=%+v, BEEF=%d", got, len(largeBytes))
	}

	small, _ := sizedBeef(t, 2, 1)
	smallBytes, err := storableBeefBytes(small)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateTransactionBEEF(ctxBg(), tx.TxID(), small); err != nil {
		t.Fatal(err)
	}
	assertTopicChargesMatchBEEFAndRebuild(t, store, uint64(len(smallBytes)), topicA, topicB)

	grown, _ := sizedBeef(t, 3, 24)
	grownBytes, err := storableBeefBytes(grown)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateTransactionBEEF(ctxBg(), tx.TxID(), grown); err != nil {
		t.Fatal(err)
	}
	assertTopicChargesMatchBEEFAndRebuild(t, store, uint64(len(grownBytes)), topicA, topicB)
}

func assertTopicChargesMatchBEEFAndRebuild(t *testing.T, store *Storage, want uint64, topics ...string) {
	t.Helper()
	for _, topic := range topics {
		live := mustTopicSize(t, store, topic)
		if live.Bytes != want {
			t.Fatalf("%s live charge=%d, want BEEF size %d", topic, live.Bytes, want)
		}
		if rebuilt := mustRebuild(t, store, topic); rebuilt != live {
			t.Fatalf("%s rebuilt %+v != live %+v", topic, rebuilt, live)
		}
	}
}
