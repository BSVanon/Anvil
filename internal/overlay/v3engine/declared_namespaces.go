package v3engine

import (
	"context"
	"fmt"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

const declaredNamespacePrefix = "dt:"
const declaredDeleteBatch = 4096

// DeclaredNamespace returns the private LevelDB namespace for the exact
// declaration bytes that built an index.
func DeclaredNamespace(manager, fingerprint string) string {
	return declaredNamespacePrefix + manager + ":" + fingerprint
}

// DeclaredManagerNamespace returns the prefix for all fingerprints of one
// manager. Valid manager names cannot contain a colon.
func DeclaredManagerNamespace(manager string) string {
	return declaredNamespacePrefix + manager + ":"
}

func declaredNamespaceHasKeys(db *leveldb.DB, namespace string) (bool, error) {
	iter := db.NewIterator(util.BytesPrefix(append([]byte(namespace), 0)), nil)
	found := iter.First()
	err := iter.Error()
	iter.Release()
	return found, err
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
	for iter.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		key := iter.Key()
		if len(keep) != 0 && len(key) >= len(keep) && string(key[:len(keep)]) == string(keep) {
			continue
		}
		batch.Delete(append([]byte(nil), key...))
		if batch.Len() == declaredDeleteBatch {
			if err := flush(); err != nil {
				return fmt.Errorf("delete declared namespace: %w", err)
			}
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
