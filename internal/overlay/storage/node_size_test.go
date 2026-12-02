package storage

import (
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

func TestGASPNodeSizeReadsFixedMetadataWithoutHydratingBEEF(t *testing.T) {
	db, err := leveldb.OpenFile(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := New(db)
	tx := overlaytest.FundingTx()
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.InsertOutputs(t.Context(), "tm_size", tx.TxID(), []uint32{0}, nil, beef, nil); err != nil {
		t.Fatal(err)
	}
	rawBytes, proofBytes, err := store.GASPNodeSize(t.Context(), tx.TxID())
	if err != nil {
		t.Fatal(err)
	}
	if rawBytes != int64(tx.Size()) || proofBytes != int64(len(tx.MerklePath.Bytes())) {
		t.Fatalf("stored sizes = raw %d proof %d, want %d/%d", rawBytes, proofBytes, tx.Size(), len(tx.MerklePath.Bytes()))
	}
	if value, err := db.Get(gaspNodeSizeKey(tx.TxID()), nil); err != nil || len(value) != gaspNodeSizeRecordBytes {
		t.Fatalf("size record = %d bytes, %v", len(value), err)
	}
}
