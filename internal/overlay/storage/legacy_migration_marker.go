package storage

import (
	"fmt"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// legacyMigrationDoneKey records that the v2-to-v3 overlay migration has run
// (or was never needed) on this store. Once it is set, the legacy ovl: keys are
// never read again at boot, so a pruned or evicted ovl3: record is not
// re-created from them.
var legacyMigrationDoneKey = []byte(prefixProvState + "legacy-v2-migration-done")

// LegacyMigrationDone reports whether the legacy migration marker is set.
func LegacyMigrationDone(db *leveldb.DB) (bool, error) {
	done, err := db.Has(legacyMigrationDoneKey, nil)
	if err != nil {
		return false, fmt.Errorf("storage: read legacy migration marker: %w", err)
	}
	return done, nil
}

// MarkLegacyMigrationDone durably sets the legacy migration marker.
func MarkLegacyMigrationDone(db *leveldb.DB) error {
	if err := db.Put(legacyMigrationDoneKey, []byte{1}, &opt.WriteOptions{Sync: true}); err != nil {
		return fmt.Errorf("storage: write legacy migration marker: %w", err)
	}
	return nil
}

// HasProvenanceBootState reports whether any opv3: key exists, which only a
// node that has already booted a v3.9 engine over this store has written.
// Such a node ran the migration check at that boot, whatever its counts say
// now.
func HasProvenanceBootState(db *leveldb.DB) (bool, error) {
	iter := db.NewIterator(util.BytesPrefix([]byte(prefixProvState)), nil)
	defer iter.Release()
	found := iter.Next()
	if err := iter.Error(); err != nil {
		return false, fmt.Errorf("storage: scan provenance state: %w", err)
	}
	return found, nil
}
