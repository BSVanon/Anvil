package storage

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

var errSimulatedProvenanceCrash = errors.New("simulated provenance crash")

func TestConditionalProvenanceMigration(t *testing.T) {
	for _, test := range []struct {
		name   string
		closed bool
		public int
	}{{"closed protects history", true, 0}, {"open preserves history", false, 1}} {
		t.Run(test.name, func(t *testing.T) {
			store, db := newStore(t)
			txid := makeHash(0x71)
			if err := store.InsertOutputs(context.Background(), topicA, txid, []uint32{0, 1}, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			spent := &transaction.Outpoint{Txid: *txid, Index: 1}
			if err := store.MarkUTXOsAsSpent(context.Background(), []*transaction.Outpoint{spent}, topicA, makeHash(0x72)); err != nil {
				t.Fatal(err)
			}
			if err := store.InitializeProvenance(context.Background(), test.closed); err != nil {
				t.Fatal(err)
			}
			for _, vout := range []uint32{0, 1} {
				op := &transaction.Outpoint{Txid: *txid, Index: vout}
				marked, err := db.Has(protectedKey(topicA, op), nil)
				if err != nil || marked != test.closed {
					t.Fatalf("vout %d protected=%t, %v", vout, marked, err)
				}
			}
			page, err := store.FindUTXOsForTopic(publicRequest(), topicA, 0, 0, false)
			if err != nil || len(page) != test.public {
				t.Fatalf("public page len=%d, %v", len(page), err)
			}
			internal, err := store.FindUTXOsForTopic(context.Background(), topicA, 0, 0, false)
			if err != nil || len(internal) != 1 {
				t.Fatalf("internal page len=%d, %v", len(internal), err)
			}
		})
	}
}

func TestProvenanceMigrationSkipsUndecodableOutputAndFailsClosed(t *testing.T) {
	store, db := newStore(t)
	txid := makeHash(0x72)
	if err := store.InsertOutputs(t.Context(), topicA, txid, []uint32{0}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	op := &transaction.Outpoint{Txid: *txid, Index: 0}
	if err := db.Put(outputKey(topicA, op), []byte("{"), nil); err != nil {
		t.Fatal(err)
	}

	if err := store.InitializeProvenance(t.Context(), true); err != nil {
		t.Fatalf("initialize provenance: %v", err)
	}
	migrationSkipped, activationSkipped := store.ProvenanceSkippedRecords()
	if migrationSkipped != 1 || activationSkipped != 1 {
		t.Fatalf("skipped migration/activation=%d/%d, want 1/1", migrationSkipped, activationSkipped)
	}
	if protected, err := db.Has(protectedKey(topicA, op), nil); err != nil || !protected {
		t.Fatalf("damaged output protected=%t err=%v", protected, err)
	}
	page, err := store.FindUTXOsForTopic(publicRequest(), topicA, 0, 0, false)
	if err != nil || len(page) != 0 {
		t.Fatalf("public page=%v err=%v", page, err)
	}
	topic := topicA
	if output, err := store.FindOutput(publicRequest(), op, &topic, nil, false); err == nil || output != nil {
		t.Fatalf("public direct output=%v err=%v", output, err)
	}
}

func TestClosedMigrationResumesAfterBoundedBatch(t *testing.T) {
	store, db := newStore(t)
	txid := makeHash(0x73)
	outputs := sequentialVouts(provenanceRecordsPerBatch + 1)
	if err := store.InsertOutputs(context.Background(), topicA, txid, outputs, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	store.provenanceBatchHook = func(phase string, processed int) error {
		if phase == "migration" && processed == provenanceRecordsPerBatch {
			return errSimulatedProvenanceCrash
		}
		return nil
	}
	if err := store.InitializeProvenance(context.Background(), true); !errors.Is(err, errSimulatedProvenanceCrash) {
		t.Fatalf("first boot = %v", err)
	}

	restarted := New(db)
	if err := restarted.InitializeProvenance(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	for _, vout := range []uint32{0, uint32(len(outputs) - 1)} {
		op := &transaction.Outpoint{Txid: *txid, Index: vout}
		if marked, _ := db.Has(protectedKey(topicA, op), nil); !marked {
			t.Fatalf("vout %d was not migrated", vout)
		}
	}
	if _, err := db.Get(provenanceMigrationKey, nil); !errors.Is(err, leveldb.ErrNotFound) {
		t.Fatalf("migration progress remains: %v", err)
	}
	if !restarted.provenanceActive() {
		t.Fatal("closed restart did not activate")
	}
}

func TestActivationBuildResumesAndIndexesOnlyPublicUnspent(t *testing.T) {
	store, db := newStore(t)
	if err := store.InitializeProvenance(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	publicTx := makeHash(0x74)
	outputs := sequentialVouts(provenanceRecordsPerBatch + 1)
	if err := store.InsertOutputs(ingress(provenance.IngressPublic), topicA, publicTx, outputs, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	protectedTx := makeHash(0x75)
	if err := store.InsertOutputs(ingress(provenance.IngressMember), topicA, protectedTx, []uint32{0}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	spent := &transaction.Outpoint{Txid: *publicTx, Index: 0}
	if err := store.MarkUTXOsAsSpent(context.Background(), []*transaction.Outpoint{spent}, topicA, makeHash(0x76)); err != nil {
		t.Fatal(err)
	}

	restarted := New(db)
	restarted.provenanceBatchHook = func(phase string, processed int) error {
		if phase == "activation" && processed == provenanceRecordsPerBatch {
			return errSimulatedProvenanceCrash
		}
		return nil
	}
	if err := restarted.InitializeProvenance(context.Background(), false); !errors.Is(err, errSimulatedProvenanceCrash) {
		t.Fatalf("activation boot = %v", err)
	}
	finished := New(db)
	if err := finished.InitializeProvenance(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	page, err := finished.FindUTXOsForTopic(publicRequest(), topicA, 0, 0, false)
	if err != nil || len(page) != len(outputs)-1 {
		t.Fatalf("public activation page len=%d want=%d err=%v", len(page), len(outputs)-1, err)
	}
	if got := countPrefix(t, db, []byte(prefixPublicScore+topicA+":")); got != len(outputs)-1 {
		t.Fatalf("public score keys=%d want=%d", got, len(outputs)-1)
	}
	protectedOp := &transaction.Outpoint{Txid: *protectedTx, Index: 0}
	if indexed, _ := db.Has(publicScoreKey(topicA, 1700000000, protectedOp), nil); indexed {
		t.Fatal("activation indexed protected output")
	}
	if indexed, _ := db.Has(publicScoreKey(topicA, 1700000000, spent), nil); indexed {
		t.Fatal("activation indexed spent output")
	}
	if _, err := db.Get(provenanceActivationKey, nil); !errors.Is(err, leveldb.ErrNotFound) {
		t.Fatalf("activation progress remains: %v", err)
	}
}

func TestActiveDefaultFollowsNamedPeerMode(t *testing.T) {
	for _, test := range []struct {
		name, topic string
		closed      bool
		seed        byte
	}{{"closed defaults member", topicA, true, 0x77}, {"open defaults public", topicB, false, 0x78}} {
		t.Run(test.name, func(t *testing.T) {
			store, db := newStore(t)
			if err := store.InitializeProvenance(context.Background(), test.closed); err != nil {
				t.Fatal(err)
			}
			txid := makeHash(test.seed)
			if err := store.InsertOutputs(context.Background(), test.topic, txid, []uint32{0}, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			op := &transaction.Outpoint{Txid: *txid, Index: 0}
			if marked, _ := db.Has(protectedKey(test.topic, op), nil); marked != test.closed {
				t.Fatalf("protected=%t want=%t", marked, test.closed)
			}
		})
	}
}

func TestProvenanceActivationIsPermanent(t *testing.T) {
	_, db := newStore(t)
	closedBoot := New(db)
	if err := closedBoot.InitializeProvenance(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	openBoot := New(db)
	if err := openBoot.InitializeProvenance(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if !openBoot.provenanceActive() {
		t.Fatal("node lost persisted activation after named peers were removed")
	}
	txid := makeHash(0x79)
	if err := openBoot.InsertOutputs(context.Background(), topicA, txid, []uint32{0}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := countPrefix(t, db, []byte(prefixPublicScore+topicA+":")); got != 1 {
		t.Fatal("permanently active node did not index a later public output")
	}
}

func sequentialVouts(count int) []uint32 {
	out := make([]uint32, count)
	for i := range out {
		out[i] = uint32(i)
	}
	return out
}

func countPrefix(t *testing.T, db *leveldb.DB, prefix []byte) int {
	t.Helper()
	iter := db.NewIterator(util.BytesPrefix(prefix), nil)
	defer iter.Release()
	count := 0
	for iter.Next() {
		count++
	}
	if err := iter.Error(); err != nil {
		t.Fatal(fmt.Errorf("count %q: %w", prefix, err))
	}
	return count
}
