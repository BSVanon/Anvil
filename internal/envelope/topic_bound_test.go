package envelope

import (
	"strings"
	"testing"

	"github.com/syndtr/goleveldb/leveldb/util"
)

func signedTopicEnvelope(topic string, durable bool, payload string) *Envelope {
	env := &Envelope{Type: "data", Topic: topic, Payload: payload, TTL: 300, Timestamp: 1710000000}
	if durable {
		env.TTL, env.Durable = 0, true
	}
	env.Sign(testKey())
	return env
}

// A topic is the key of every index entry of its envelope, and a public
// envelope writes one entry per ':' in it, each holding the whole topic. A
// topic as long as the 1 MiB body therefore wrote gigabytes. The store refuses
// a topic past its bound, and one at the bound is stored.
func TestIngestRefusesATopicOverTheBound(t *testing.T) {
	store, err := NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	store.SetMaxTopicBytes(64)
	atBound := strings.Repeat("a:", 32)
	if err := store.Ingest(signedTopicEnvelope(atBound, true, "x")); err != nil {
		t.Fatalf("a topic of exactly the bound was refused: %v", err)
	}
	over := atBound + "a"
	for _, durable := range []bool{true, false} {
		if err := store.Ingest(signedTopicEnvelope(over, durable, "x")); err == nil {
			t.Fatalf("a topic of %d bytes over a 64-byte bound was stored (durable=%v)", len(over), durable)
		}
	}
	long := strings.Repeat(":", 300)
	if err := store.Ingest(signedTopicEnvelope(long, true, "x")); err == nil {
		t.Fatal("a 300-byte topic of colons was stored")
	}
	if got := store.CountDurable(); got != 1 {
		t.Fatalf("durable envelopes = %d, want only the one at the bound", got)
	}
}

// The default bound lets ordinary topic names through and refuses a topic that
// would write an index many times its size.
func TestIngestDefaultTopicBound(t *testing.T) {
	store, err := NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.Ingest(signedTopicEnvelope("oracle:rates:bsv", true, "x")); err != nil {
		t.Fatalf("an ordinary topic was refused: %v", err)
	}
	if err := store.Ingest(signedTopicEnvelope(strings.Repeat("a:", 200), true, "x")); err == nil {
		t.Fatal("a 400-byte topic was stored under the default bound")
	}
}

// CheckDurableCapacity measures what the durable envelopes hold on disk, index
// entries and origin records included: for a topic with many ':' segments the
// indexes are many times the envelope itself, and a store counted without them
// could hold far more than max_durable_store_mb.
func TestDurableCapacityCountsIndexEntries(t *testing.T) {
	store, err := NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.SetMaxDurableStoreMB(1024)
	if err := store.Ingest(signedTopicEnvelope(strings.Repeat("seg:", 60)+"end", true, "x")); err != nil {
		t.Fatal(err)
	}
	var onDisk int64
	iter := store.db.NewIterator(util.BytesPrefix(nil), nil)
	for iter.Next() {
		if strings.HasPrefix(string(iter.Key()), "m:") { // migration markers
			continue
		}
		onDisk += int64(len(iter.Key()) + len(iter.Value()))
	}
	iter.Release()
	counted, full := store.CheckDurableCapacity()
	if full {
		t.Fatal("a nearly empty store reads full")
	}
	if counted < onDisk*9/10 {
		t.Fatalf("CheckDurableCapacity counted %d bytes of the %d the envelope's records and indexes hold", counted, onDisk)
	}
}
