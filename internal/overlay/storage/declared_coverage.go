package storage

import (
	"bytes"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// DeclaredNamespacePrefix identifies declared lookup namespaces.
const DeclaredNamespacePrefix = "dt:"

// DeclaredManagerNamespace is the prefix for all fingerprints of one manager.
func DeclaredManagerNamespace(topic string) string { return DeclaredNamespacePrefix + topic + ":" }

// StageDeclaredCoverageDeletes removes matching markers in the caller's batch.
func StageDeclaredCoverageDeletes(db database, batch *leveldb.Batch, topic string, keep []byte) error {
	iter := db.NewIterator(util.BytesPrefix([]byte(DeclaredManagerNamespace(topic))), nil)
	defer iter.Release()
	for iter.Next() {
		key := iter.Key()
		separator := bytes.IndexByte(key, 0)
		if separator >= 0 && len(key) == separator+2 && key[separator+1] == 'c' && !bytes.Equal(key, keep) {
			batch.Delete(bytes.Clone(key))
		}
	}
	return WrapReadError(iter.Error())
}

func declaredCoverageInvalidationKey(topic string) []byte {
	return []byte("declared-coverage-invalid:" + topic)
}

func (s *Storage) stageDeclaredCoverageInvalidation(batch *leveldb.Batch, topic string) error {
	// A namespace can be absent during replay and later be restored with its
	// old marker. Carry the invalidation even if there is no marker to delete.
	batch.Put(declaredCoverageInvalidationKey(topic), nil)
	return StageDeclaredCoverageDeletes(s.db, batch, topic, nil)
}

// DeclaredCoverageInvalidated reports whether debt settled without its lookup.
func (s *Storage) DeclaredCoverageInvalidated(topic string) (bool, error) {
	return ReadResult(s.db.Has(declaredCoverageInvalidationKey(topic), nil))
}

// ClearDeclaredCoverageInvalidation is called after coverage has been rebuilt.
func (s *Storage) ClearDeclaredCoverageInvalidation(topic string) error {
	return s.db.Delete(declaredCoverageInvalidationKey(topic), &opt.WriteOptions{Sync: true})
}

// DropUndecodableOwedWithoutDeclaredCoverage also invalidates coverage for the absent lookup.
func (s *Storage) DropUndecodableOwedWithoutDeclaredCoverage(pair OwedPair, retire func() error) (bool, error) {
	return s.dropUndecodableOwed(pair, retire, true)
}
