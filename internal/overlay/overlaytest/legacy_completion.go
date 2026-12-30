package overlaytest

import (
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/syndtr/goleveldb/leveldb"
)

// RemoveLegacyFailedPairCompletion models a v3.10.3 callback failure after
// seeding membership with the current InsertOutputs. Reopen the store for
// the test so its owed count is loaded from disk.
func RemoveLegacyFailedPairCompletion(t testing.TB, db *leveldb.DB, topic string, txid *chainhash.Hash) {
	t.Helper()
	suffix := topic + ":" + txid.String()
	batch := new(leveldb.Batch)
	batch.Delete([]byte("appl3:" + suffix))
	batch.Delete([]byte("owe:" + suffix))
	if err := db.Write(batch, nil); err != nil {
		t.Fatalf("clear completion for v3.10.3 gap: %v", err)
	}
}
