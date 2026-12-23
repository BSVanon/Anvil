package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestRetentionPublishesCoveredMintBeforeItsWithdrawal(t *testing.T) {
	testRetentionWithdrawsCoveredMint(t, false)
}

func TestRetentionWithdrawsOnlyRemovedOutputOfCoveredMint(t *testing.T) {
	testRetentionWithdrawsCoveredMint(t, true)
}

// A mint whose first local admission failed has tm_example removed. The
// removal intent stays while the mint covers the name. Once the withdrawal of
// output 0 is signed, the mint is published exactly as minted, locally and at
// the tracker, and only then the withdrawal, so tm_wanted ends live at output
// 1 without a second mint.
func testRetentionWithdrawsCoveredMint(t *testing.T, mixed bool) {
	t.Helper()
	names := []string{"tm_example"}
	if mixed {
		names = mixedNames
	}
	r := newRemovalOrder(t, names, false, false, orderT1)
	r.remove("tm_example")
	if _, err := os.Stat(filepath.Join(r.f.ops.DataDir, "declared-advert-removals.json")); err != nil {
		t.Fatalf("coverage failed to preserve the removal intent: %v", err)
	}
	r.settle(r.mint)
	r.syncClean()
	withdrawal := r.onlyWithdrawal()
	if !slices.Equal(withdrawal.Intent.Outpoints, []string{r.outpoint(0)}) {
		t.Fatalf("withdrawal selected %v, want only %s", withdrawal.Intent.Outpoints, r.outpoint(0))
	}
	// The whole mint reaches each store before the withdrawal does.
	r.assertSent(orderT1, r.mintID())
	r.assertLive(names...)
	if slices.Contains(r.local, withdrawal.Original.TxID) {
		t.Fatal("the withdrawal was admitted locally in the pass that published its mint")
	}
	r.settle(signedTx(t, withdrawal))
	r.syncClean()
	r.assertSent(orderT1, r.mintID(), withdrawal.Original.TxID)
	r.assertLocalBefore(r.mintID(), withdrawal.Original.TxID)
	r.assertLive(names[1:]...)
	r.syncClean()
	if entries := r.entries(); len(entries) != 0 || r.p.mints != 1 {
		t.Fatalf("journal kept %d entries after %d mints", len(entries), r.p.mints)
	}
	r.assertSent(orderT1, r.mintID(), withdrawal.Original.TxID)
}
