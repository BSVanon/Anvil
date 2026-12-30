package lookups

import (
	"context"

	"github.com/BSVanon/Anvil/internal/overlay/overlayctx"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/syndtr/goleveldb/leveldb"
)

func hasBootAdmission(ctx context.Context, db *leveldb.DB, key []byte) (bool, error) {
	if !overlayctx.IsBootAdmission(ctx) {
		return false, nil
	}
	return storage.ReadResult(db.Has(key, nil))
}
