package wallet

import (
	"context"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// TestReconcileTerminalMarkYieldsToARecordWrittenElsewhere is the rollback
// check: a marked transaction that gets a dead record of its own while the
// marks are not read (an earlier release, which ignores the terminal key
// family, running after a rollback) is examined again on the re-upgrade:
// the mark is dropped and its listed change is released by the record.
func TestReconcileTerminalMarkYieldsToARecordWrittenElsewhere(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	store := h.counting()
	_, members, change := h.deadChains(1, 3, 4600)
	start := time.Now()
	h.fillPass(store, start, 0)
	leaf := members[len(members)-1]
	if h.terminalMarkOf(leaf) == nil {
		t.Fatal("the leaf was not marked")
	}
	if err := writeDeadRecord(context.Background(), h.store, leaf, DeadTxRecord{Root: h.mineConflict(6), Depth: 6}); err != nil {
		t.Fatal(err)
	}
	h.reopen(ReconcileConfig{})
	store = h.counting()
	h.fillPass(store, start, 3)
	if h.terminalMarkOf(leaf) != nil || h.listed(change[0]) {
		t.Fatal("a marked transaction with a dead record kept its mark and its change")
	}
}

// TestReconcileTerminalNeedsEveryParentFailed: a failed transaction waiting
// on a pending wallet parent, which the pending pass will still resolve, is
// not marked; nor is one with an input from outside the wallet.
func TestReconcileTerminalNeedsEveryParentFailed(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	store := h.counting()
	coin := randomOutpoint(4700)
	h.spends.unspent(coin.key())
	P := h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
	h.ev.set(P, arcSaid("SEEN_ON_NETWORK"))
	out := h.addOutput(P, 0, "default", true)
	C := h.addFailed(h.spendTx(outpoint{txid: P}))
	h.spentBy(out, h.rowID(C))
	h.addOutput(C, 0, "default", true)
	h.fillPass(store, time.Now(), 0)
	if h.terminalMarkOf(C) != nil || h.r.Snapshot().Totals.BackfillTerminalMarked != 0 {
		t.Fatal("a failed transaction waiting on a pending parent was marked terminal")
	}
}
