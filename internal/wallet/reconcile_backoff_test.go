package wallet

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

func holdsWithPrefix(b *reconcileBackoff, prefix string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for key := range b.entries {
		if strings.HasPrefix(key, prefix) {
			n++
		}
	}
	return n
}

// TestReconcileBackoffGenerationHold: a generation-scoped hold answers only
// for its generation, and a newer generation's hold replaces it under the
// same key, starting over.
func TestReconcileBackoffGenerationHold(t *testing.T) {
	b := newReconcileBackoff()
	b.failGen("k", 0)
	if !b.heldGen("k", 0) || b.heldGen("k", 1) || b.held("k") {
		t.Fatal("a generation-0 hold must answer for generation 0 only")
	}
	b.failGen("k", 0)
	b.failGen("k", 1)
	if len(b.entries) != 1 || !b.heldGen("k", 1) || b.heldGen("k", 0) || b.entries["k"].failures != 1 {
		t.Fatalf("the newer generation's hold did not replace the old one: %+v", b.entries)
	}
}

// TestReconcileBackoffFullTableCountsADroppedHold: a hold the full table has
// no room for is not stored and is counted; holds of an older generation
// make room.
func TestReconcileBackoffFullTableCountsADroppedHold(t *testing.T) {
	b := newReconcileBackoff()
	for i := 0; i < reconcileBackoffLimit; i++ {
		b.fail(fmt.Sprint("fault:", i))
	}
	if b.fail("new") || b.droppedCount() != 1 || b.held("new") {
		t.Fatalf("a hold past a full table: dropped %d", b.droppedCount())
	}

	b = newReconcileBackoff()
	for i := 0; i < reconcileBackoffLimit; i++ {
		b.failGen(fmt.Sprint("unproven:", i), 0)
	}
	if !b.failGen("x", 1) || !b.fail("fault") || b.droppedCount() != 0 || len(b.entries) != 2 {
		t.Fatalf("stale generation holds did not make room: %d entries, dropped %d", len(b.entries), b.droppedCount())
	}
}

// TestReconcileNewRecordLeavesNoStaleUnprovenHold: a failed T held as not
// proven dead is examined again once a new dead record is written, and its
// new hold replaces the old one: the table keeps one hold for it.
func TestReconcileNewRecordLeavesNoStaleUnprovenHold(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	coinA := randomOutpoint(60)
	h.spends.unspent(coinA.key())
	A := h.addFailed(h.spendTx(coinA))
	h.addOutput(A, 0, "default", true)
	h.cycle()
	if n := holdsWithPrefix(h.r.backoff, "backfill-unproven:"); n != 1 {
		t.Fatalf("%d unproven holds, want 1", n)
	}

	coinB := randomOutpoint(61)
	B := h.addFailed(h.spendTx(coinB))
	h.addOutput(B, 0, "default", true)
	h.spends.spentBy(coinB.key(), h.mineConflict(6), true)
	for i := 0; i < 3; i++ {
		h.cycle()
	}
	if record, err := readDeadRecord(context.Background(), h.store, B); err != nil || record == nil {
		t.Fatalf("B has no dead record: %v", err)
	}
	if n := holdsWithPrefix(h.r.backoff, "backfill-unproven:"); n != 1 ||
		!h.r.backoff.heldGen(fillUnprovenKey(A), h.r.recordGen) {
		t.Fatalf("%d unproven holds after the record, want A's alone at the new generation", n)
	}
}

// TestReconcileFullHoldTableIsCounted: a cycle whose fault hold finds the
// table full counts it in holds_dropped.
func TestReconcileFullHoldTableIsCounted(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	for i := 0; i < reconcileBackoffLimit; i++ {
		h.r.backoff.fail(fmt.Sprint("filler:", i))
	}
	P := h.addPending(h.spendTx(randomOutpoint(70)), wdk.TxStatusUnproven)
	h.ev.set(P, sourceFault(spv.BEEFSourceARC, "down"), sourceFault(spv.BEEFSourceWoC, "down"))
	out := h.cycle()
	if out.counts.HoldsDropped == 0 || h.r.Snapshot().Totals.HoldsDropped != out.counts.HoldsDropped {
		t.Fatalf("a dropped hold was not counted: %+v", out.counts)
	}
}
