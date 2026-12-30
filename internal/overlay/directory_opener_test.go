package overlay

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/store"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	levelerrors "github.com/syndtr/goleveldb/leveldb/errors"
	levelstorage "github.com/syndtr/goleveldb/leveldb/storage"
	"github.com/syndtr/goleveldb/leveldb/util"
)

func TestFaultHarnessDirectoryDefault(t *testing.T) {
	path := filepath.Join(t.TempDir(), "overlay")
	key, value := []byte("directory-fixture"), []byte("persisted")

	legacy, err := store.OpenWithRecover(path, nil)
	require.NoError(t, err)
	require.NoError(t, legacy.Put(key, value, nil))
	require.NoError(t, legacy.CompactRange(util.Range{}))
	require.NoError(t, legacy.Close())

	d, err := NewDirectory(path)
	require.NoError(t, err)
	require.Equal(t, 6*time.Hour, d.ttl)
	got, err := d.DB().Get(key, nil)
	require.NoError(t, err)
	require.Equal(t, value, got)
	secondKey := []byte("written-after-reopen")
	require.NoError(t, d.DB().Put(secondKey, value, nil))
	require.NoError(t, d.DB().CompactRange(util.Range{}))
	require.NoError(t, d.Close())

	// Open the same files with the original nil options and default comparator.
	legacy, err = leveldb.OpenFile(path, nil)
	require.NoError(t, err)
	got, err = legacy.Get(secondKey, nil)
	require.NoError(t, err)
	require.Equal(t, value, got)
	require.NoError(t, legacy.Close())

	manifests, err := filepath.Glob(filepath.Join(path, "MANIFEST-*"))
	require.NoError(t, err)
	require.NotEmpty(t, manifests)
	for _, name := range manifests {
		require.NoError(t, os.WriteFile(name, []byte("corrupt manifest"), 0o600))
	}
	_, err = leveldb.OpenFile(path, nil)
	require.ErrorAs(t, err, new(*levelerrors.ErrCorrupted))

	d, err = NewDirectory(path)
	require.NoError(t, err)
	defer func() { require.NoError(t, d.Close()) }()
	for _, name := range [][]byte{key, secondKey} {
		got, err := d.DB().Get(name, nil)
		require.NoError(t, err)
		require.Equal(t, value, got)
	}
}

func TestFaultHarnessDirectoryDefaultOptions(t *testing.T) {
	// File compatibility and recovery also work with non-nil options such as
	// NoSync. Pin the default call directly because LevelDB hides its options.
	file, err := parser.ParseFile(token.NewFileSet(), "directory.go", nil, parser.SkipObjectResolution)
	require.NoError(t, err)
	var constructor *ast.FuncDecl
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == "NewDirectoryWithTTL" {
			constructor = fn
			break
		}
	}
	require.NotNil(t, constructor)
	var calls []*ast.CallExpr
	ast.Inspect(constructor.Body, func(node ast.Node) bool {
		if call, ok := node.(*ast.CallExpr); ok {
			if selector, ok := call.Fun.(*ast.SelectorExpr); ok && selector.Sel.Name == "OpenWithRecoveryStatus" {
				calls = append(calls, call)
			}
		}
		return true
	})
	require.Len(t, calls, 1)
	require.Len(t, calls[0].Args, 3)
	options, ok := calls[0].Args[1].(*ast.Ident)
	require.True(t, ok && options.Name == "nil", "default store.OpenWithRecoveryStatus options must be nil")
}

func TestFaultHarnessDirectoryBacking(t *testing.T) {
	path := filepath.Join(t.TempDir(), "overlay")
	backing, err := levelstorage.OpenFile(path, false)
	require.NoError(t, err)
	defer func() { require.NoError(t, backing.Close()) }()
	key, value := []byte("directory-fixture"), []byte("persisted")

	open := func(got string) (levelstorage.Storage, error) {
		require.Equal(t, path, got)
		return backing, nil
	}
	d, err := NewDirectory(path, open)
	require.NoError(t, err)
	require.Equal(t, DefaultSHIPTTL, d.ttl)
	db := d.DB()
	require.NoError(t, db.Put(key, value, nil))
	require.NoError(t, d.Close())
	_, err = db.Get(key, nil)
	require.ErrorIs(t, err, leveldb.ErrClosed)

	failure := errors.New("read manifest failed")
	d, err = NewDirectory(path, func(string) (levelstorage.Storage, error) {
		return failingDirectoryBacking{backing, failure}, nil
	})
	require.Nil(t, d)
	require.ErrorIs(t, err, failure)
	d, err = NewDirectory(path, func(string) (levelstorage.Storage, error) {
		return nil, failure
	})
	require.Nil(t, d)
	require.ErrorIs(t, err, failure)

	// The database releases its lock on close and failure. The caller's
	// storage remains open and can serve a new database on the same files.
	d, err = NewDirectory(path, open)
	require.NoError(t, err)
	defer func() { require.NoError(t, d.Close()) }()
	got, err := d.DB().Get(key, nil)
	require.NoError(t, err)
	require.Equal(t, value, got)
}

type failingDirectoryBacking struct {
	levelstorage.Storage
	err error
}

func (b failingDirectoryBacking) GetMeta() (levelstorage.FileDesc, error) {
	return levelstorage.FileDesc{}, b.err
}
