package storage

import (
	"bytes"
	"encoding/binary"
	"errors"
	"path/filepath"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/iterator"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

type abandonmentTestDB struct {
	database
	onRead    func()
	refuse    error
	batch     []byte
	listScans int
}

func (d *abandonmentTestDB) Get(key []byte, opts *opt.ReadOptions) ([]byte, error) {
	if d.onRead != nil && bytes.HasPrefix(key, []byte(owedPrefix)) {
		d.onRead()
	}
	return d.database.Get(key, opts)
}

func (d *abandonmentTestDB) Write(batch *leveldb.Batch, opts *opt.WriteOptions) error {
	if d.refuse != nil {
		d.batch = bytes.Clone(batch.Dump())
		return d.refuse
	}
	return d.database.Write(batch, opts)
}

func (d *abandonmentTestDB) NewIterator(r *util.Range, opts *opt.ReadOptions) iterator.Iterator {
	if r != nil && bytes.Equal(r.Start, []byte(abandonmentListPrefix)) {
		d.listScans++
	}
	return d.database.NewIterator(r, opts)
}

func TestOwedAbandonmentChecksAvailabilityInsideWrite(t *testing.T) {
	_, db := newStore(t)
	wrapped := &abandonmentTestDB{database: db}
	store := newStorage(wrapped)
	pair := OwedPair{Topic: topicA}
	body, err := encodeOwedRecord(t.Context(), []uint32{0}, nil)
	require.NoError(t, err)
	require.NoError(t, db.Put(owedKey(pair.Topic, &pair.Txid), body, nil))
	failed := false
	wrapped.onRead = func() { failed = true }
	refusal := errors.New("namespace unavailable")
	added, err := store.AbandonLookupGuarded(pair, AbandonedLookup{ErrorClass: "test"}, func(write func() error) error {
		if store.insertMu.TryLock() {
			store.insertMu.Unlock()
			t.Error("availability checked outside the owed write lock")
		}
		if failed {
			return refusal
		}
		return write()
	})
	require.ErrorIs(t, err, refusal)
	require.False(t, added)
	entries, err := store.Abandonments()
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestOwedAbandonmentCapDedupeAndAtomicWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store")
	db, err := leveldb.OpenFile(path, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	wrapped := &abandonmentTestDB{database: db}
	store := newStorage(wrapped)
	failure := AbandonedLookup{Service: "ls_neutral", ErrorClass: "test"}
	body, err := encodeOwedRecord(t.Context(), []uint32{0, 1}, nil)
	require.NoError(t, err)
	pair := OwedPair{Topic: topicB}
	key := owedKey(pair.Topic, &pair.Txid)
	require.NoError(t, db.Put(key, body, nil))
	assertActive := func(total, a, b int) {
		t.Helper()
		counter, ok := any(store).(interface {
			ActiveAbandonmentCounts(...string) (int, map[string]int, error)
		})
		require.True(t, ok, "stored active counters missing")
		before := wrapped.listScans
		got, counts, err := counter.ActiveAbandonmentCounts(topicA, topicB)
		require.NoError(t, err)
		require.Equal(t, total, got)
		require.Equal(t, map[string]int{topicA: a, topicB: b}, counts)
		require.Equal(t, before, wrapped.listScans, "counts iterated the operator list")
	}
	wrapped.refuse = errors.New("batch refused")
	added, err := store.AbandonLookup(pair, failure)
	require.ErrorIs(t, err, wrapped.refuse)
	require.False(t, added)
	for _, k := range [][]byte{key, []byte(abandonmentSequence), []byte(abandonmentTopicPrefix + topicB), abandonmentListKey(1), []byte(abandonmentActive), []byte("oab:active:topic:" + topicB)} {
		require.Contains(t, string(wrapped.batch), string(k))
	}
	count, err := store.AbandonmentCount()
	require.NoError(t, err)
	require.Zero(t, count)
	entries, err := store.Abandonments()
	require.NoError(t, err)
	require.Empty(t, entries)
	wrapped.refuse = nil
	assertActive(0, 0, 0)

	add := func(pair OwedPair, failure AbandonedLookup) {
		t.Helper()
		added, err := store.AbandonLookup(pair, failure)
		require.NoError(t, err)
		require.True(t, added)
	}
	add(pair, failure)
	failure.ErrorClass = "changed"
	added, err = store.AbandonLookup(pair, failure)
	require.NoError(t, err)
	require.False(t, added)
	add(pair, AbandonedLookup{Service: "ls_other", ErrorClass: "test"})
	add(pair, AbandonedLookup{Vout: 1, Service: "ls_neutral", ErrorClass: "test"})

	assertActive(3, 0, 3)
	entries, err = store.Abandonments()
	require.NoError(t, err)
	require.NoError(t, store.ResolveAbandonment(entries[1]))
	require.NoError(t, store.ResolveAbandonment(entries[1]))
	assertActive(2, 0, 2)

	for i := uint64(1); i <= abandonmentLimit+10; i++ {
		var id chainhash.Hash
		binary.BigEndian.PutUint64(id[:], i)
		pair := OwedPair{Topic: topicA, Txid: id}
		require.NoError(t, db.Put(owedKey(pair.Topic, &id), body, nil))
		add(pair, failure)
	}
	assertActive(abandonmentLimit, abandonmentLimit, 0)
	// Model a previous-format database with only the lifetime and total counts.
	require.NoError(t, db.Delete([]byte("oab:active:ready"), nil))
	require.NoError(t, db.Delete([]byte("oab:active:topic:"+topicA), nil))
	require.NoError(t, db.Close())
	db, err = leveldb.OpenFile(path, nil)
	require.NoError(t, err)
	wrapped = &abandonmentTestDB{database: db}
	store = newStorage(wrapped)
	require.Equal(t, 1, wrapped.listScans, "legacy counters should backfill once")
	assertActive(abandonmentLimit, abandonmentLimit, 0)
	store = newStorage(wrapped)
	require.Equal(t, 1, wrapped.listScans, "reopen should use persisted counters")
	assertActive(abandonmentLimit, abandonmentLimit, 0)
	entries, err = store.Abandonments()
	require.NoError(t, err)
	require.Len(t, entries, abandonmentLimit)
	for i, entry := range entries {
		require.Equal(t, uint64(i+11), binary.BigEndian.Uint64(entry.Txid[:]))
	}
	for topic, want := range map[string]int{topicA: abandonmentLimit + 10, topicB: 3, "": abandonmentLimit + 13} {
		var topics []string
		if topic != "" {
			topics = append(topics, topic)
		}
		count, err := store.AbandonmentCount(topics...)
		require.NoError(t, err)
		require.Equal(t, want, count)
	}
}

func TestAbandonmentsWithEmptyTopic(t *testing.T) {
	db, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "overlay"), nil)
	require.NoError(t, err)
	defer db.Close()
	store := New(db)
	t.Run("list skips empty topic", func(t *testing.T) {
		id := &chainhash.Hash{}
		require.NoError(t, db.Put(owedKey("tm_neutral", id), []byte{0xff}, nil))
		dropped, err := store.DropUndecodableOwed(OwedPair{Topic: "tm_neutral", Txid: *id}, nil)
		require.NoError(t, err)
		require.True(t, dropped)
		require.NoError(t, db.Put(abandonmentListKey(2), []byte(`{"Topic":""}`), nil))
		entries, err := store.Abandonments()
		require.NoError(t, err)
		require.Len(t, entries, 1)
		require.Equal(t, "tm_neutral", entries[0].Topic)
	})
	t.Run("drop refuses empty topic", func(t *testing.T) {
		id := &chainhash.Hash{1}
		require.NoError(t, db.Put(owedKey("", id), []byte{0xff}, nil))
		dropped, err := store.DropUndecodableOwed(OwedPair{Txid: *id}, nil)
		require.Error(t, err)
		require.False(t, dropped)
		present, err := store.HasOwed("", id)
		require.NoError(t, err)
		require.True(t, present)
	})
}
