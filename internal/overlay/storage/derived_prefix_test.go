package storage

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

func TestF3DerivedPrefix(t *testing.T) {
	const topic, prefix = "tm_test_derived", "test_derived:"
	RegisterDerivedPrefix(topic, prefix)
	t.Cleanup(func() {
		derivedPrefixes.mu.Lock()
		delete(derivedPrefixes.byTopic, topic)
		derivedPrefixes.mu.Unlock()
	})
	store, db := newStore(t)
	rev, err := store.CaptureTopicRevision(topic)
	require.NoError(t, err)
	batch := new(leveldb.Batch)
	batch.Put([]byte(prefix+"row"), []byte("current"))
	ok, err := store.CommitIfRevision(topic, rev, batch)
	require.NoError(t, err)
	require.True(t, ok)
	row, err := db.Get([]byte(prefix+"row"), nil)
	require.NoError(t, err)
	require.Equal(t, "current", string(row))

	batch.Put([]byte(prefixOutput+"foreign"), nil)
	ok, err = store.CommitIfRevision(topic, rev, batch)
	require.ErrorIs(t, err, errAnnotationKey)
	require.False(t, ok)
	require.ErrorIs(t, store.CommitDerivedPage(topic, func() (*leveldb.Batch, error) { return batch, nil }), errAnnotationKey)
	batch.Reset()
	batch.Delete([]byte(prefix + "row"))
	require.NoError(t, store.CommitDerivedPage(topic, func() (*leveldb.Batch, error) { return batch, nil }))
	_, err = db.Get([]byte(prefix+"row"), nil)
	require.ErrorIs(t, err, leveldb.ErrNotFound)
}
