package storage

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

func TestConcurrentFirstArrivalsKeepOneProvenance(t *testing.T) {
	store, db := newStore(t)
	if err := store.InitializeProvenance(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	txid := makeHash(0x92)
	entered, release := make(chan struct{}), make(chan struct{})
	var first sync.Once
	store.beforeInsertWriteHook = func() {
		first.Do(func() {
			close(entered)
			<-release
		})
	}

	memberDone := make(chan error, 1)
	go func() {
		memberDone <- store.InsertOutputs(ingress(provenance.IngressMember), topicA, txid, []uint32{0}, nil, nil, nil)
	}()
	<-entered
	publicDone := make(chan error, 1)
	go func() {
		publicDone <- store.InsertOutputs(ingress(provenance.IngressPublic), topicA, txid, []uint32{0}, nil, nil, nil)
	}()
	select {
	case err := <-publicDone:
		t.Fatalf("second insert passed the first-seen critical section early: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	if err := <-memberDone; err != nil {
		t.Fatal(err)
	}
	if err := <-publicDone; !errors.Is(err, ErrAppliedInFlight) {
		t.Fatalf("second insert = %v, want the applied fence", err)
	}

	op := &transaction.Outpoint{Txid: *txid, Index: 0}
	protected, _ := db.Has(protectedKey(topicA, op), nil)
	public, _ := db.Has(publicScoreKey(topicA, 1700000000, op), nil)
	if protected == public {
		t.Fatalf("protected=%v public=%v, want exactly one provenance", protected, public)
	}
	page, err := store.FindUTXOsForTopic(publicRequest(), topicA, 0, 0, false)
	if err != nil || (len(page) == 1) != public {
		t.Fatalf("public page=%v err=%v disagrees with public marker=%v", outpointStrings(page), err, public)
	}
}

func TestExistingOutputRearrivalRepairsSharedTransactionData(t *testing.T) {
	store, db := newStore(t)
	if err := store.InitializeProvenance(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	tx := transaction.NewTransaction()
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: script.NewFromBytes([]byte{0x51})})
	txid := tx.TxID()
	store.SetClock(func() time.Time { return time.Unix(10, 0) })
	seedLegacyProvenanceOutput(t, store, &transaction.Outpoint{Txid: *txid}, true)
	if exists, _ := db.Has(appliedKey(topicA, txid), nil); exists {
		t.Fatal("test setup unexpectedly wrote appl3")
	}

	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	store.SetClock(func() time.Time { return time.Unix(20, 0) })
	if err := store.InsertOutputs(ingress(provenance.IngressPublic), topicA, txid, []uint32{0}, []*transaction.Outpoint{makeOutpoint(0x93, 1)}, beef, []*chainhash.Hash{makeHash(0x94)}); err != nil {
		t.Fatal(err)
	}
	for name, key := range map[string][]byte{
		"beef3": beefKey(txid), "txco3": txConsumedKey(txid), "anci3": ancillaryKey(txid),
	} {
		if exists, _ := db.Has(key, nil); !exists {
			t.Fatalf("%s was not repaired", name)
		}
	}
	op := &transaction.Outpoint{Txid: *txid, Index: 0}
	out, err := store.FindOutput(context.Background(), op, &[]string{topicA}[0], nil, false)
	if err != nil || out.Score != 10 {
		t.Fatalf("record changed on repair: %+v, %v", out, err)
	}
	if protected, _ := db.Has(protectedKey(topicA, op), nil); !protected {
		t.Fatal("repair changed protected provenance")
	}
	if public, _ := db.Has(publicScoreKey(topicA, 10, op), nil); public {
		t.Fatal("repair added public provenance")
	}
}

func seedLegacyProvenanceOutput(t *testing.T, store *Storage, op *transaction.Outpoint, protected bool) {
	t.Helper()
	score := float64(store.now().Unix())
	rec := &record{TxidHex: op.Txid.String(), Index: op.Index, Topic: topicA, Score: score,
		MerkleState: uint8(engine.MerkleStateUnmined), Allowance: true}
	body, err := encodeRecord(rec)
	if err != nil {
		t.Fatal(err)
	}
	batch := new(leveldb.Batch)
	batch.Put(outputKey(topicA, op), body)
	batch.Put(txidIndexKey(&op.Txid, topicA, op.Index), nil)
	batch.Put(topicIndexKey(topicA, score, op), nil)
	batch.Put(merkleIndexKey(topicA, rec.MerkleState, op), nil)
	if protected {
		batch.Put(protectedKey(topicA, op), nil)
	} else if store.provenanceActive() {
		batch.Put(publicScoreKey(topicA, score, op), nil)
	}
	if err := store.db.Write(batch, nil); err != nil {
		t.Fatal(err)
	}
	if protected {
		store.noteProtectedTopic(topicA)
	}
}
