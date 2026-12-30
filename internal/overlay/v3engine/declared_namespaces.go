package v3engine

import (
	"bytes"
	"context"
	"fmt"

	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

const declaredNamespacePrefix = storage.DeclaredNamespacePrefix
const declaredDeleteBatch = 4096

// DeclaredNamespace returns the private LevelDB namespace for the exact
// declaration bytes that built an index.
func DeclaredNamespace(manager, fingerprint string) string {
	return DeclaredManagerNamespace(manager) + fingerprint
}

// DeclaredManagerNamespace returns the prefix for all fingerprints of one
// manager. Valid manager names cannot contain a colon.
func DeclaredManagerNamespace(manager string) string {
	return storage.DeclaredManagerNamespace(manager)
}

// InvalidateDeclaredNamespaceCompletions makes retained generations other
// than keepFingerprint ineligible to report themselves as current.
func InvalidateDeclaredNamespaceCompletions(db *leveldb.DB, manager, keepFingerprint string) error {
	var keep []byte
	if keepFingerprint != "" {
		keep = declaredlookup.CompletionMarkerKey(DeclaredNamespace(manager, keepFingerprint))
	}
	batch := new(leveldb.Batch)
	if err := storage.StageDeclaredCoverageDeletes(db, batch, manager, keep); err != nil {
		return err
	}
	if batch.Len() == 0 {
		return nil
	}
	return db.Write(batch, &opt.WriteOptions{Sync: true})
}

// DeleteDeclaredNamespaces removes a manager's old index keys in bounded
// batches. keepFingerprint may be empty to remove every fingerprint.
func DeleteDeclaredNamespaces(ctx context.Context, db *leveldb.DB, manager, keepFingerprint string) error {
	prefix := []byte(DeclaredManagerNamespace(manager))
	var keep []byte
	if keepFingerprint != "" {
		keep = append([]byte(DeclaredNamespace(manager, keepFingerprint)), 0)
	}
	iter := db.NewIterator(util.BytesPrefix(prefix), nil)
	defer iter.Release()
	batch := new(leveldb.Batch)
	flush := func() error {
		if batch.Len() == 0 {
			return nil
		}
		if err := db.Write(batch, nil); err != nil {
			return err
		}
		batch.Reset()
		return nil
	}
	queueDelete := func(key []byte) error {
		batch.Delete(append([]byte(nil), key...))
		if batch.Len() == declaredDeleteBatch {
			return flush()
		}
		return nil
	}
	var currentUsageKey []byte
	for iter.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		key := iter.Key()
		if len(keep) != 0 && len(key) >= len(keep) && string(key[:len(keep)]) == string(keep) {
			continue
		}
		if separator := bytes.IndexByte(key, 0); separator >= 0 {
			usageKey := append(append([]byte(nil), key[:separator+1]...), 'u')
			if !bytes.Equal(usageKey, currentUsageKey) {
				if err := queueDelete(usageKey); err != nil {
					return fmt.Errorf("delete declared namespace: %w", err)
				}
				currentUsageKey = usageKey
			}
			if bytes.Equal(key, currentUsageKey) {
				continue
			}
		}
		if err := queueDelete(key); err != nil {
			return fmt.Errorf("delete declared namespace: %w", err)
		}
	}
	if err := iter.Error(); err != nil {
		return fmt.Errorf("iterate declared namespace: %w", err)
	}
	if err := flush(); err != nil {
		return fmt.Errorf("delete declared namespace: %w", err)
	}
	return nil
}
