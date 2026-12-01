package envelope

import (
	"bytes"
	"errors"
	"fmt"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/syndtr/goleveldb/leveldb"
)

func originEnvelope(t *testing.T, key *ec.PrivateKey, payload string, timestamp int64, durable bool) *Envelope {
	t.Helper()
	env := &Envelope{Type: "data", Topic: "origin:test", Payload: payload, Timestamp: timestamp, Durable: durable}
	if !durable {
		env.TTL = 300
	}
	env.Sign(key)
	return env
}

func cloneOriginEnvelope(t *testing.T, env *Envelope) *Envelope {
	t.Helper()
	raw, err := env.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	cloned, err := UnmarshalEnvelope(raw)
	if err != nil {
		t.Fatal(err)
	}
	return cloned
}

func TestEnvelopeOriginFirstSeenWinsAndReplacementGetsNewOrigin(t *testing.T) {
	store, err := NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	key, _ := ec.NewPrivateKey()

	protected := originEnvelope(t, key, "same", 10, true)
	if err := store.IngestFrom(protected, ClassOrigin(7, false)); err != nil {
		t.Fatal(err)
	}
	if err := store.IngestFrom(cloneOriginEnvelope(t, protected), OpenOrigin()); err != nil {
		t.Fatal(err)
	}
	if got := store.OriginFor(protected); got.Floor != EgressMembersOnly || got.Kind != SourceClass || got.ClassID != 7 {
		t.Fatalf("protected-first origin = %+v", got)
	}

	public := originEnvelope(t, key, "public-first", 20, false)
	if err := store.IngestFrom(public, OpenOrigin()); err != nil {
		t.Fatal(err)
	}
	if err := store.IngestFrom(cloneOriginEnvelope(t, public), MemberOrigin()); err != nil {
		t.Fatal(err)
	}
	if got := store.OriginFor(public); got.Floor != EgressPublicOK || got.Kind != SourceOpen {
		t.Fatalf("public-first origin = %+v", got)
	}

	// Durable primary keys omit timestamps. A differently timestamped envelope
	// therefore replaces the old item and must receive its own origin.
	replacement := originEnvelope(t, key, "same", 30, true)
	if protected.Key() != replacement.Key() {
		t.Fatal("fixture does not exercise a durable primary replacement")
	}
	if err := store.IngestFrom(replacement, OpenOrigin()); err != nil {
		t.Fatal(err)
	}
	if got := store.OriginFor(replacement); got.Floor != EgressPublicOK || got.Kind != SourceOpen {
		t.Fatalf("replacement origin = %+v", got)
	}
}

func TestEnvelopeOriginRecordMustNameExactStoredValue(t *testing.T) {
	store, err := NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	key, _ := ec.NewPrivateKey()
	env := originEnvelope(t, key, "bound", 10, true)
	if err := store.IngestFrom(env, OpenOrigin()); err != nil {
		t.Fatal(err)
	}
	primary := durablePrimaryKey(env.Topic, env.Key())
	if err := store.db.Delete(originSideKey(primary), nil); err != nil {
		t.Fatal(err)
	}
	if got := store.OriginFor(env); got.Floor != EgressMembersOnly {
		t.Fatalf("missing record read as %+v", got)
	}
	if err := store.db.Put(originSideKey(primary), []byte("invalid"), nil); err != nil {
		t.Fatal(err)
	}
	if got := store.OriginFor(env); got.Floor != EgressMembersOnly {
		t.Fatalf("invalid record read as %+v", got)
	}
	if err := store.db.Put(originSideKey(primary), encodeOriginRecord(OpenOrigin(), []byte("different envelope")), nil); err != nil {
		t.Fatal(err)
	}
	if got := store.OriginFor(env); got.Floor != EgressMembersOnly {
		t.Fatalf("stale record read as %+v", got)
	}
	page, err := store.QueryGossipTopicPrefix("origin", 10, PageCursor{}, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 0 {
		t.Fatalf("stale public side record served %d envelopes", len(page))
	}
}

func TestEnvelopeDeleteRemovesOriginSideRecord(t *testing.T) {
	store, err := NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	key, _ := ec.NewPrivateKey()
	env := originEnvelope(t, key, "delete", 10, true)
	if err := store.IngestFrom(env, OpenOrigin()); err != nil {
		t.Fatal(err)
	}
	primary := durablePrimaryKey(env.Topic, env.Key())
	if ok, _ := store.db.Has(originSideKey(primary), nil); !ok {
		t.Fatal("origin side record was not written")
	}
	deleted, err := store.Delete(env.Topic, env.Key())
	if err != nil || !deleted {
		t.Fatalf("Delete() = %t, %v", deleted, err)
	}
	if ok, _ := store.db.Has(originSideKey(primary), nil); ok {
		t.Fatal("origin side record survived envelope delete")
	}
}

func TestEnvelopeOriginMigrationResumesFromPartialState(t *testing.T) {
	path := t.TempDir()
	db, err := leveldb.OpenFile(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	key, _ := ec.NewPrivateKey()
	var envs []*Envelope
	for i := int64(1); i <= 3; i++ {
		env := originEnvelope(t, key, fmt.Sprintf("old-%d", i), i, true)
		raw, marshalErr := env.Marshal()
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		primary := durablePrimaryKey(env.Topic, env.Key())
		if err := db.Put(primary, raw, nil); err != nil {
			t.Fatal(err)
		}
		if i == 1 {
			if err := db.Put(originSideKey(primary), encodeOriginRecord(MemberOrigin(), raw), nil); err != nil {
				t.Fatal(err)
			}
		}
		envs = append(envs, env)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	var migrations []string
	store, err := NewStore(path, 3600, 65536, func(name string) error {
		migrations = append(migrations, name)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, env := range envs {
		if got := store.OriginFor(env); got.Floor != EgressMembersOnly {
			t.Fatalf("migrated origin = %+v", got)
		}
	}
	page, err := store.QueryGossipTopicPrefix("origin", 10, PageCursor{}, false, true)
	if err != nil || len(page) != 0 {
		t.Fatalf("old envelope public page = %d, %v", len(page), err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if len(migrations) != 2 || migrations[0] != envelopeIndexMigration || migrations[1] != envelopeOriginMigration {
		t.Fatalf("migration starts = %v", migrations)
	}

	store, err = NewStore(path, 3600, 65536, func(name string) error {
		return errors.New("unexpected repeated migration: " + name)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
}

func TestEnvelopeOriginMigrationStopsAfterBatchAndRestarts(t *testing.T) {
	path := t.TempDir()
	store, err := NewStore(path, 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	key, _ := ec.NewPrivateKey()
	envs := make([]*Envelope, 0, originMigrationBatch+1)
	for i := 0; i <= originMigrationBatch; i++ {
		env := originEnvelope(t, key, fmt.Sprintf("interrupt-%d", i), int64(i+1), true)
		if err := store.IngestFrom(env, OpenOrigin()); err != nil {
			t.Fatal(err)
		}
		envs = append(envs, env)
		if err := store.db.Delete(originSideKey(durablePrimaryKey(env.Topic, env.Key())), nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.db.Delete(durableOriginReady, nil); err != nil {
		t.Fatal(err)
	}
	stopped := errors.New("stop after first origin batch")
	err = store.initializeDurableOrigins(nil, func(processed int) error {
		if processed != originMigrationBatch {
			t.Fatalf("batch hook processed %d, want %d", processed, originMigrationBatch)
		}
		return stopped
	})
	if !errors.Is(err, stopped) {
		t.Fatalf("interrupted migration error = %v", err)
	}
	page, queryErr := store.QueryGossipTopicPrefix("origin", 10, PageCursor{}, false, true)
	if queryErr != nil || len(page) != 0 {
		t.Fatalf("untagged data was selectable for an open requester: page=%d err=%v", len(page), queryErr)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	var migrations []string
	store, err = NewStore(path, 3600, 65536, func(name string) error {
		migrations = append(migrations, name)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if len(migrations) != 1 || migrations[0] != envelopeOriginMigration {
		t.Fatalf("restart migrations = %v", migrations)
	}
	for _, env := range envs {
		if got := store.OriginFor(env); got.Floor != EgressMembersOnly {
			t.Fatalf("restart left origin %+v", got)
		}
	}
}

func TestOriginReconciliationDeletesOrphanSideRecord(t *testing.T) {
	path := t.TempDir()
	store, err := NewStore(path, 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	key, _ := ec.NewPrivateKey()
	env := originEnvelope(t, key, "orphan", 1, true)
	if err := store.IngestFrom(env, OpenOrigin()); err != nil {
		t.Fatal(err)
	}
	primary := durablePrimaryKey(env.Topic, env.Key())
	side := originSideKey(primary)
	if err := store.db.Delete(primary, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = NewStore(path, 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if exists, err := store.db.Has(side, nil); err != nil || exists {
		t.Fatalf("orphan origin side record exists=%t err=%v", exists, err)
	}
}

func TestEnvelopeGossipIndexCrossesLongProtectedRun(t *testing.T) {
	store, err := NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	key, _ := ec.NewPrivateKey()
	public := originEnvelope(t, key, "public", 1, true)
	if err := store.IngestFrom(public, OpenOrigin()); err != nil {
		t.Fatal(err)
	}
	for i := int64(2); i < 600; i++ {
		env := originEnvelope(t, key, fmt.Sprintf("protected-%d", i), i, true)
		if err := store.IngestFrom(env, MemberOrigin()); err != nil {
			t.Fatal(err)
		}
	}
	page, err := store.QueryGossipTopicPrefix("origin", 2, PageCursor{}, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 1 || !bytes.Equal([]byte(page[0].Payload), []byte(public.Payload)) {
		t.Fatalf("public page = %+v", page)
	}
}

func TestOriginPrefixesStayOutsideV380Ranges(t *testing.T) {
	v380Prefixes := [][]byte{[]byte("d:"), []byte("x1:"), []byte("u1:"), []byte("g1:"), []byte("m:")}
	for _, current := range [][]byte{prefixOrigin, prefixGossipPublic, prefixGossipNoHeartbeat, prefixGossipPublicNoHeartbeat} {
		for _, old := range v380Prefixes {
			if bytes.HasPrefix(current, old) || bytes.HasPrefix(old, current) {
				t.Fatalf("new prefix %q overlaps v3.8.0 range %q", current, old)
			}
		}
	}
}
