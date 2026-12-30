package api

import (
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	levelstorage "github.com/syndtr/goleveldb/leveldb/storage"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// Keep the selected primary in its own table. Uncached data block reads
// reach this reader, while later healthy admissions remain writable.
type completionLookupReadFault struct {
	levelstorage.Storage
	table levelstorage.FileDesc
	fail  atomic.Bool
	hits  atomic.Int32
}

func newCompletionLookupReadFault(t *testing.T, key []byte, value []byte) (*completionLookupReadFault, *leveldb.DB) {
	t.Helper()
	fault := &completionLookupReadFault{Storage: levelstorage.NewMemStorage()}
	t.Cleanup(func() { require.NoError(t, fault.Close()) })
	db, err := leveldb.Open(fault, &opt.Options{DisableBlockCache: true})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	require.NoError(t, db.Put(key, value, nil))
	require.NoError(t, db.CompactRange(util.Range{}))
	tables, err := fault.List(levelstorage.TypeTable)
	require.NoError(t, err)
	require.Len(t, tables, 1)
	fault.table = tables[0]
	return fault, db
}

func (f *completionLookupReadFault) Open(fd levelstorage.FileDesc) (levelstorage.Reader, error) {
	reader, err := f.Storage.Open(fd)
	if err != nil || fd.Type != levelstorage.TypeTable {
		return reader, err
	}
	return completionLookupReader{Reader: reader, fault: f, fd: fd}, nil
}

type completionLookupReader struct {
	levelstorage.Reader
	fault *completionLookupReadFault
	fd    levelstorage.FileDesc
}

func (r completionLookupReader) ReadAt(p []byte, off int64) (int, error) {
	if r.fault.fail.Load() && r.fd == r.fault.table {
		r.fault.hits.Add(1)
		return 0, completionDamageReadError
	}
	return r.Reader.ReadAt(p, off)
}
