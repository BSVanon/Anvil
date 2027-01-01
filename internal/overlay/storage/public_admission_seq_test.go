package storage

import (
	"context"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

type admissionWriteProbe struct {
	database
	after func()
}

func (db *admissionWriteProbe) Write(batch *leveldb.Batch, wo *opt.WriteOptions) error {
	if err := db.database.Write(batch, wo); err != nil {
		return err
	}
	db.after()
	return nil
}

func requirePublicAdmissionSeq(t *testing.T, view FocusView, topic string, want uint64) {
	t.Helper()
	if seq, err := PublicAdmissionSeq(view, topic); err != nil || seq != want {
		t.Fatalf("sequence for %q = %d, %v, want %d", topic, seq, err, want)
	}
}

func TestPublicAdmissionSeqSnapshots(t *testing.T) {
	store, db := newStore(t)
	legacy := makeOutpoint(0x30, 0)
	seedLegacyProvenanceOutput(t, store, legacy, false)
	old := focusSnapshot(t, db)
	requirePublicAdmissionSeq(t, old, topicA, 0)
	requireFocus(t, old, legacy, FocusOptions{Public: true}, Live)

	public := makeOutpoint(0x31, 0)
	publicOpts := FocusOptions{Public: true}
	observedBefore, writes := false, 0
	probe := &admissionWriteProbe{database: db}
	probe.after = func() {
		writes++
		view := focusSnapshot(t, db)
		requirePublicAdmissionSeq(t, view, topicA, 1)
		requireFocus(t, view, public, publicOpts, Live)
	}
	store.db = probe
	store.beforeInsertWriteHook = func() {
		observedBefore = true
		view := focusSnapshot(t, db)
		requirePublicAdmissionSeq(t, view, topicA, 0)
		requireFocus(t, view, public, publicOpts, Absent)
	}
	if err := store.InsertOutputs(ingress(provenance.IngressPublic), topicA, &public.Txid, []uint32{0}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if !observedBefore || writes != 1 {
		t.Fatalf("insert reached pre-write hook = %t and performed %d batches", observedBefore, writes)
	}
	store.db, store.beforeInsertWriteHook = db, nil
	beforeProtected := focusSnapshot(t, db)
	requirePublicAdmissionSeq(t, old, topicA, 0)
	requireFocus(t, old, public, publicOpts, Absent)
	requirePublicAdmissionSeq(t, beforeProtected, topicA, 1)

	protected := makeOutpoint(0x32, 0)
	if err := store.InsertOutputs(ingress(provenance.IngressMember), topicA, &protected.Txid, []uint32{0, 1}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	afterProtected := focusSnapshot(t, db)
	requirePublicAdmissionSeq(t, afterProtected, topicA, 1)
	requireFocus(t, afterProtected, protected, publicOpts, Protected)

	// InsertOutputs receives one ingress for the whole call. A mixed set
	// retains the legacy protected row and admits only the new public vouts.
	mixed := makeOutpoint(0x33, 0)
	seedLegacyProvenanceOutput(t, store, mixed, true)
	beforeMixed := focusSnapshot(t, db)
	if err := store.InsertOutputs(ingress(provenance.IngressPublic), topicA, &mixed.Txid, []uint32{0, 1, 1, 2}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	afterMixed := focusSnapshot(t, db)
	requirePublicAdmissionSeq(t, beforeMixed, topicA, 1)
	requirePublicAdmissionSeq(t, afterMixed, topicA, 3)
	requirePublicAdmissionSeq(t, afterMixed, topicB, 0)
	requireFocus(t, afterMixed, mixed, publicOpts, Protected)
	for _, index := range []uint32{1, 2} {
		op := &transaction.Outpoint{Txid: mixed.Txid, Index: index}
		requireFocus(t, beforeMixed, op, publicOpts, Absent)
		requireFocus(t, afterMixed, op, publicOpts, Live)
	}
}

func TestPublicAdmissionSeqPublication(t *testing.T) {
	store, db := newStore(t)
	ctx := context.Background()
	if err := store.InitializeProvenance(ctx, true); err != nil {
		t.Fatal(err)
	}
	public, protected := makeOutpoint(0x34, 0), makeOutpoint(0x35, 0)
	if err := store.InsertOutputs(ingress(provenance.IngressPublic), topicA, &public.Txid, []uint32{0}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertOutputs(ingress(provenance.IngressMember), topicA, &protected.Txid, []uint32{0}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	before := focusSnapshot(t, db)
	publicOpts := FocusOptions{Public: true}
	requireFocus(t, before, protected, publicOpts, Protected)
	requirePublicAdmissionSeq(t, before, topicA, 1)

	writes := 0
	store.db = &admissionWriteProbe{database: db, after: func() {
		writes++
		after := focusSnapshot(t, db)
		requireFocus(t, after, protected, publicOpts, Live)
		requirePublicAdmissionSeq(t, after, topicA, 2)
	}}
	publish := func() {
		t.Helper()
		if err := store.MakeOutputsPublic(ctx, topicA, []*transaction.Outpoint{protected}); err != nil {
			t.Fatal(err)
		}
	}
	publish()
	if writes != 1 {
		t.Fatalf("publication wrote %d batches, want 1", writes)
	}
	requireFocus(t, before, protected, publicOpts, Protected)
	requirePublicAdmissionSeq(t, before, topicA, 1)

	publish()
	if writes != 1 {
		t.Fatalf("repeat publication brought writes to %d, want 1", writes)
	}
	requirePublicAdmissionSeq(t, focusSnapshot(t, db), topicA, 2)

	scoreKey := publicScoreKey(topicA, float64(store.now().Unix()), protected)
	if err := db.Delete(scoreKey, nil); err != nil {
		t.Fatal(err)
	}
	publish()
	if restored, err := db.Has(scoreKey, nil); err != nil || !restored || writes != 2 {
		t.Fatalf("public score restored = %t, err = %v, total writes = %d, want 2", restored, err, writes)
	}
	requirePublicAdmissionSeq(t, focusSnapshot(t, db), topicA, 2)
}

func TestPublicAdmissionSeqMigration(t *testing.T) {
	for _, tc := range []struct {
		name             string
		closed           bool
		seq              uint64
		live, spentClass FocusClass
	}{
		{name: "open", seq: 2, live: Live, spentClass: Spent},
		{name: "closed", closed: true, live: Protected, spentClass: Protected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newMigrationDB(t)
			seedLegacyOutput(t, db, topicA, 0x36, 0, false)
			seedLegacyOutput(t, db, topicA, 0x36, 1, true)
			live, spent := makeOutpoint(0x36, 0), makeOutpoint(0x36, 1)
			publicOpts := FocusOptions{Public: true}
			before := focusSnapshot(t, db)
			requireFocus(t, before, live, publicOpts, Absent)
			requirePublicAdmissionSeq(t, before, topicA, 0)

			ctx, opts := context.Background(), MigrateOptions{Closed: tc.closed}
			if stats, err := Migrate(ctx, db, opts); err != nil || stats.Migrated != 2 {
				t.Fatalf("first migration = %+v, %v, want 2 migrated", stats, err)
			}
			after := focusSnapshot(t, db)
			requireFocus(t, after, live, publicOpts, tc.live)
			requireFocus(t, after, spent, publicOpts, tc.spentClass)
			requirePublicAdmissionSeq(t, after, topicA, tc.seq)

			if stats, err := Migrate(ctx, db, opts); err != nil || stats.AlreadyMigrated != 2 {
				t.Fatalf("repeat migration = %+v, %v, want 2 already migrated", stats, err)
			}
			requirePublicAdmissionSeq(t, focusSnapshot(t, db), topicA, tc.seq)
		})
	}
}
