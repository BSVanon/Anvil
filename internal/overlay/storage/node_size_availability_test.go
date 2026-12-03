package storage

import (
	"errors"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/syndtr/goleveldb/leveldb"
)

func TestGASPNodeSizeDistinguishesCompletedBackfillMiss(t *testing.T) {
	db, err := leveldb.OpenFile(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := New(db)
	txid := chainhash.DoubleHashH([]byte("missing node size"))

	if _, _, err := store.GASPNodeSize(t.Context(), &txid); !errors.Is(err, leveldb.ErrNotFound) || strings.Contains(err.Error(), "permanently unavailable") {
		t.Fatalf("pre-backfill miss = %v, want temporary not found", err)
	}
	if _, err := store.BackfillGASPNodeSizes(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.GASPNodeSize(t.Context(), &txid); !errors.Is(err, leveldb.ErrNotFound) || !strings.Contains(err.Error(), "permanently unavailable") {
		t.Fatalf("completed-backfill miss = %v, want permanent not found", err)
	}
}
