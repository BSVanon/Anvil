package storage

import (
	"errors"
	"fmt"

	"github.com/BSVanon/Anvil/internal/errclass"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/iterator"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// ErrRead identifies a failed storage read, preserving the underlying cause.
var ErrRead = &errclass.FixedClass{Class: "storage_read", Message: "overlay storage read failed"}

// WrapReadError preserves the store's absence and context semantics.
func WrapReadError(err error) error {
	if err == nil || errors.Is(err, leveldb.ErrNotFound) || errors.Is(err, ErrRead) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrRead, err)
}

// ReadResult annotates the error from a point read.
func ReadResult[T any](value T, err error) (T, error) {
	return value, WrapReadError(err)
}

// completionReadDB annotates engine reads at the adapter, before they can
// reach engine callbacks, boot intent recovery or completion repair.
type completionReadDB struct{ database }

func (db completionReadDB) Get(key []byte, reads *opt.ReadOptions) ([]byte, error) {
	return ReadResult(db.database.Get(key, reads))
}

func (db completionReadDB) Has(key []byte, reads *opt.ReadOptions) (bool, error) {
	return ReadResult(db.database.Has(key, reads))
}

func (db completionReadDB) NewIterator(r *util.Range, reads *opt.ReadOptions) iterator.Iterator {
	return completionReadIterator{db.database.NewIterator(r, reads)}
}

type completionReadIterator struct{ iterator.Iterator }

func (i completionReadIterator) Error() error { return WrapReadError(i.Iterator.Error()) }
