package overlay

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

func TestDirectorySalvageRetainsSentinelOnDeleteFailure(t *testing.T) {
	path := t.TempDir()
	db, err := leveldb.OpenFile(path, nil)
	require.NoError(t, err)
	key := []byte(MessageBoxRecipientIndexMarker)
	require.NoError(t, db.Put(key, []byte{1}, &opt.WriteOptions{Sync: true}))
	require.NoError(t, db.Close())
	require.NoError(t, markDirectorySalvage(path))

	readonly, err := leveldb.OpenFile(path, &opt.Options{ReadOnly: true})
	require.NoError(t, err)
	require.ErrorIs(t, finishDirectorySalvage(path, readonly), leveldb.ErrReadOnly)
	require.NoError(t, readonly.Close())
	require.FileExists(t, filepath.Join(path, directorySalvageMarker))

	dir, err := NewDirectory(path)
	require.NoError(t, err)
	defer dir.Close()
	_, err = dir.DB().Get(key, nil)
	require.ErrorIs(t, err, leveldb.ErrNotFound)
	_, err = os.Stat(filepath.Join(path, directorySalvageMarker))
	require.ErrorIs(t, err, os.ErrNotExist)
}
