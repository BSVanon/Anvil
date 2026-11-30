package overlay

import (
	"encoding/json"

	"github.com/syndtr/goleveldb/leveldb/util"
)

// RemoveSLAPProviderByIdentity removes legacy gossip-directory SLAP records
// for identity. Canonical on-chain federation storage is intentionally not
// touched here.
func (d *Directory) RemoveSLAPProviderByIdentity(identity string) {
	identity = normalizeDirectoryIdentity(identity)
	d.mu.Lock()
	defer d.mu.Unlock()

	var toDelete [][]byte
	iter := d.db.NewIterator(util.BytesPrefix(prefixSLAP), nil)
	defer iter.Release()
	for iter.Next() {
		var entry ProviderEntry
		if err := json.Unmarshal(iter.Value(), &entry); err != nil {
			continue
		}
		if normalizeDirectoryIdentity(entry.IdentityPub) == identity {
			key := append([]byte(nil), iter.Key()...)
			toDelete = append(toDelete, key)
		}
	}
	for _, key := range toDelete {
		_ = d.db.Delete(key, nil)
	}
}
