package overlaytest

import (
	"bytes"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

// DamagedStoredBEEF reserializes the valid stored BEEF's newest transaction in
// the legacy format, then changes its trailing hasBump flag to the value
// observed after a storage fault.
func DamagedStoredBEEF(t testing.TB, stored []byte) []byte {
	t.Helper()
	beef, err := transaction.NewBeefFromBytes(stored)
	if err != nil {
		t.Fatalf("overlaytest: source BEEF is invalid: %v", err)
	}
	tx := beef.FindTransactionByHash(beef.NewestTxID)
	if tx == nil {
		t.Fatal("overlaytest: source BEEF has no newest transaction")
	}
	legacy, err := tx.BEEF()
	if err != nil {
		t.Fatalf("overlaytest: serialize legacy BEEF: %v", err)
	}
	if len(legacy) == 0 || legacy[len(legacy)-1] != 0 {
		t.Fatal("overlaytest: newest transaction does not end in an unset hasBump flag")
	}
	damaged := bytes.Clone(legacy)
	damaged[len(damaged)-1] = 0xef
	if _, err := transaction.NewBeefFromBytes(damaged); err == nil || !strings.Contains(err.Error(), "invalid BEEF transaction hasBump value: 239") {
		t.Fatalf("overlaytest: damaged BEEF returned %v", err)
	}
	return damaged
}

// DamageStoredBEEFForTransaction finds the stored BEEF containing txid without
// depending on a storage key layout, then replaces it with DamagedStoredBEEF.
func DamageStoredBEEFForTransaction(t testing.TB, db *leveldb.DB, txid *chainhash.Hash) {
	t.Helper()
	iter := db.NewIterator(nil, nil)
	var key, stored []byte
	for iter.Next() {
		beef, err := transaction.NewBeefFromBytes(iter.Value())
		if err == nil && beef.NewestTxID != nil && *beef.NewestTxID == *txid {
			key = bytes.Clone(iter.Key())
			stored = bytes.Clone(iter.Value())
			break
		}
	}
	err := iter.Error()
	iter.Release()
	if err != nil {
		t.Fatalf("overlaytest: scan stored BEEF: %v", err)
	}
	if key == nil {
		t.Fatalf("overlaytest: stored BEEF for %s not found", txid)
	}
	if err := db.Put(key, DamagedStoredBEEF(t, stored), nil); err != nil {
		t.Fatalf("overlaytest: damage stored BEEF: %v", err)
	}
}
