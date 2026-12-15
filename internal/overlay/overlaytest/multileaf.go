package overlaytest

import (
	"testing"

	"github.com/bsv-blockchain/go-sdk/transaction"
)

// MergeIndependentBEEF builds one plain BEEF containing every supplied
// transaction graph. Callers use transactions with no dependency between
// their leaves to exercise aggregate BEEF storage.
func MergeIndependentBEEF(t testing.TB, txs ...*transaction.Transaction) *transaction.Beef {
	t.Helper()
	if len(txs) == 0 {
		t.Fatal("overlaytest: MergeIndependentBEEF needs at least one transaction")
	}
	merged, err := transaction.NewBeefFromTransaction(txs[0])
	if err != nil {
		t.Fatalf("overlaytest: build first BEEF: %v", err)
	}
	for _, tx := range txs[1:] {
		next, err := transaction.NewBeefFromTransaction(tx)
		if err != nil {
			t.Fatalf("overlaytest: build BEEF to merge: %v", err)
		}
		if err := merged.MergeBeef(next); err != nil {
			t.Fatalf("overlaytest: merge independent BEEF: %v", err)
		}
	}
	return merged
}
