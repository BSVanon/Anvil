package envelope

import (
	"bytes"
	"testing"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// v3101DecodeOrigin is decodeOriginRecord as v3.10.1 has it
// (git show v3.10.1:internal/envelope/origin.go): only version 1 reads.
func v3101DecodeOrigin(record, stored []byte) bool {
	if len(record) != originRecordSize || record[0] != 1 {
		return false
	}
	_, ok := decodeOriginRecord(record, stored)
	return ok
}

// v3101BootSweep is what v3.10.1's NewStore does to the origin records on the
// data dir (initializeDurableOrigins, git show
// v3.10.1:internal/envelope/store_origin_index.go): it drops every o2: record
// whose envelope is gone, and rewrites the record of every durable envelope it
// cannot decode as members-only. It scans no other key family. It is the
// copied behaviour, not the v3.10.1 binary: the same function from the v3.10.1
// sources was also run against a data dir written by this code (see the
// claims).
func v3101BootSweep(t *testing.T, db *leveldb.DB) {
	t.Helper()
	orphans := db.NewIterator(util.BytesPrefix([]byte("o2:")), nil)
	for orphans.Next() {
		primary := orphans.Key()[len("o2:"):]
		if ok, _ := db.Has(primary, nil); !ok {
			if err := db.Delete(append([]byte(nil), orphans.Key()...), nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	orphans.Release()
	durable := db.NewIterator(util.BytesPrefix([]byte("d:")), nil)
	defer durable.Release()
	for durable.Next() {
		primary := append([]byte(nil), durable.Key()...)
		stored := append([]byte(nil), durable.Value()...)
		record, err := db.Get(append([]byte("o2:"), primary...), nil)
		if err == nil && v3101DecodeOrigin(record, stored) {
			continue
		}
		member := encodeOriginRecord(MemberOrigin(), stored)
		if err := db.Put(append([]byte("o2:"), primary...), member, nil); err != nil {
			t.Fatal(err)
		}
	}
}

// A rollback runs the previous release on the same data dir. It must leave
// every envelope stored by this release as public as it was, and a return to
// this release must still count it.
func TestRollbackToThePreviousReleaseKeepsOriginAndCount(t *testing.T) {
	dir := t.TempDir()
	head, err := NewStore(dir, 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	env := signedTopicEnvelope(legacyCapacityTopic, true, "kept")
	if err := head.Ingest(env); err != nil {
		t.Fatal(err)
	}
	primary := durablePrimaryKey(env.Topic, env.Key())
	record, err := head.db.Get(originSideKey(primary), nil)
	if err != nil {
		t.Fatal(err)
	}
	if record[0] != 1 {
		t.Fatalf("origin record version %d: a release that does not know it rewrites it as members-only", record[0])
	}
	if ok, _ := head.db.Has(countMarkKey(primary), nil); !ok {
		t.Fatal("the stored envelope has no count mark")
	}
	if got := head.OriginFor(env); got.Floor != EgressPublicOK {
		t.Fatalf("stored origin %+v, want public", got)
	}
	head.maxDurableStoreB = 1 << 40
	counted, _ := head.CheckDurableCapacity()
	if alone := primaryBytes(t, head); counted < 3*alone {
		t.Fatalf("test setup: counted %d for an envelope of %d", counted, alone)
	}
	v3101BootSweep(t, head.db)
	if got, _ := head.db.Get(originSideKey(primary), nil); !bytes.Equal(got, record) {
		t.Fatalf("the previous release changed the origin record:\n got %x\nwant %x", got, record)
	}
	if err := head.Close(); err != nil {
		t.Fatal(err)
	}

	back, err := NewStore(dir, 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	defer back.Close()
	if got := back.OriginFor(env); got.Floor != EgressPublicOK || got.Kind != SourceLocal {
		t.Fatalf("after the round trip the origin is %+v, want local and public", got)
	}
	page, err := back.QueryGossipTopicPrefix(legacyCapacityTopic, 10, PageCursor{}, false, true)
	if err != nil || len(page) != 1 {
		t.Fatalf("public pull after the round trip: %d envelopes, err %v", len(page), err)
	}
	back.maxDurableStoreB = 1 << 40
	if again, _ := back.CheckDurableCapacity(); again != counted {
		t.Fatalf("count after the round trip %d, want %d", again, counted)
	}
}

// A release that predates the marks deletes envelopes without their marks. A
// mark whose envelope is gone is dropped at the next start, and one with its
// envelope stays.
func TestCountMarkWithoutAnEnvelopeIsDroppedAtStart(t *testing.T) {
	dir := t.TempDir()
	head, err := NewStore(dir, 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	kept := signedTopicEnvelope(legacyCapacityTopic, true, "kept")
	if err := head.Ingest(kept); err != nil {
		t.Fatal(err)
	}
	orphan := durablePrimaryKey("gone:topic", "key")
	if err := head.db.Put(countMarkKey(orphan), countMarkValue, nil); err != nil {
		t.Fatal(err)
	}
	if err := head.Close(); err != nil {
		t.Fatal(err)
	}
	back, err := NewStore(dir, 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	defer back.Close()
	if ok, _ := back.db.Has(countMarkKey(orphan), nil); ok {
		t.Fatal("a mark without an envelope survived the start")
	}
	if ok, _ := back.db.Has(countMarkKey(durablePrimaryKey(kept.Topic, kept.Key())), nil); !ok {
		t.Fatal("the mark of a stored envelope was dropped")
	}
}

// Deleting an envelope deletes its mark.
func TestDeletingAnEnvelopeDeletesItsCountMark(t *testing.T) {
	store := newCapacityStore(t)
	env := signedTopicEnvelope(legacyCapacityTopic, true, "gone")
	if err := store.Ingest(env); err != nil {
		t.Fatal(err)
	}
	primary := durablePrimaryKey(env.Topic, env.Key())
	store.durableMu.Lock()
	err := store.deleteDurableLocked(primary, env)
	store.durableMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if ok, _ := store.db.Has(countMarkKey(primary), nil); ok {
		t.Fatal("the mark outlived its envelope")
	}
}
