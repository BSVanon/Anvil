package spv

import (
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

// OpenStoredProofs opens the existing proof cache for offline inspection
// without allowing repair or writes.
func OpenStoredProofs(path string) (*ProofStore, error) {
	db, err := leveldb.OpenFile(path, &opt.Options{ReadOnly: true, ErrorIfMissing: true})
	if err != nil {
		return nil, err
	}
	return &ProofStore{db: db}, nil
}
