package envelope

import (
	"fmt"
	"testing"

	"github.com/syndtr/goleveldb/leveldb/util"
)

const legacyCapacityTopic = "app:x:y:z"

func newCapacityStore(t *testing.T) *Store {
	t.Helper()
	store, err := NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func fillDurable(t *testing.T, store *Store, count int) {
	t.Helper()
	for i := 0; i < count; i++ {
		if err := store.Ingest(signedTopicEnvelope(legacyCapacityTopic, true, fmt.Sprintf("p%03d", i))); err != nil {
			t.Fatal(err)
		}
	}
}

// markStoredBeforeCounting removes every count mark, which is what a store
// upgraded from a release that did not count index entries holds: origin
// records and no marks.
func markStoredBeforeCounting(t *testing.T, store *Store) {
	t.Helper()
	iter := store.db.NewIterator(util.BytesPrefix(prefixCountMark), nil)
	defer iter.Release()
	for iter.Next() {
		if err := store.db.Delete(append([]byte(nil), iter.Key()...), nil); err != nil {
			t.Fatal(err)
		}
	}
}

func primaryBytes(t *testing.T, store *Store) int64 {
	t.Helper()
	var size int64
	iter := store.db.NewIterator(util.BytesPrefix(prefixDurable), nil)
	defer iter.Release()
	for iter.Next() {
		size += int64(len(iter.Key()) + len(iter.Value()))
	}
	return size
}

// A store upgraded from a version that counted the envelopes alone must not
// read fuller because the count grew: envelopes stored before count as they
// did, and a store at 40% of its capacity by that count still takes durable
// writes. Envelopes stored after count their index and origin entries.
func TestUpgradedDurableStoreKeepsItsCountedSize(t *testing.T) {
	const envelopes = 30
	upgraded := newCapacityStore(t)
	fillDurable(t, upgraded, envelopes)
	markStoredBeforeCounting(t, upgraded)
	base := primaryBytes(t, upgraded)

	fresh := newCapacityStore(t)
	fillDurable(t, fresh, envelopes)
	fresh.maxDurableStoreB = 1 << 40
	counted, _ := fresh.CheckDurableCapacity()

	capacity := base * 100 / 40
	if counted < capacity {
		t.Fatalf("test setup: counting the index entries gives %d, not past the %d capacity", counted, capacity)
	}
	upgraded.maxDurableStoreB = capacity
	if size, full := upgraded.CheckDurableCapacity(); full || size != base {
		t.Fatalf("upgraded store counts %d (full=%v); want the %d it counted before", size, full, base)
	}
	// Storing an envelope it already holds changes nothing.
	if err := upgraded.Ingest(signedTopicEnvelope(legacyCapacityTopic, true, "p000")); err != nil {
		t.Fatalf("durable write refused right after the upgrade: %v", err)
	}
	if size, _ := upgraded.CheckDurableCapacity(); size != base {
		t.Fatalf("re-storing an envelope held before the upgrade moved the count from %d to %d", base, size)
	}
	// A new envelope counts its index and origin entries as well as itself.
	if err := upgraded.Ingest(signedTopicEnvelope(legacyCapacityTopic, true, "new")); err != nil {
		t.Fatalf("durable write refused right after the upgrade: %v", err)
	}
	grown, _ := upgraded.CheckDurableCapacity()
	envelopeAlone := primaryBytes(t, upgraded) - base
	if grown-base < 3*envelopeAlone {
		t.Fatalf("a new envelope of %d bytes added %d to the count; its index and origin entries are missing", envelopeAlone, grown-base)
	}
}

// A fresh store has nothing stored before the count, so everything is counted.
func TestFreshDurableStoreCountsEveryIndexEntry(t *testing.T) {
	store := newCapacityStore(t)
	fillDurable(t, store, 5)
	store.maxDurableStoreB = 1 << 40
	counted, _ := store.CheckDurableCapacity()
	if alone := primaryBytes(t, store); counted < 3*alone {
		t.Fatalf("a fresh store counts %d bytes for envelopes of %d: index and origin entries are missing", counted, alone)
	}
}
