package wallet

import "testing"

// TestReconcileBacklogCountsTheBackfill: with no pending rows the pending
// pass settles at once, but the backfill's rows still to examine are the
// backlog until its pass settles too.
func TestReconcileBacklogCountsTheBackfill(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{Batch: 1})
	for i := 0; i < 3; i++ {
		coin := randomOutpoint(80 + i)
		h.spends.unspent(coin.key())
		T := h.addFailed(h.spendTx(coin))
		h.addOutput(T, 0, "default", true)
	}
	out := h.cycle()
	snap := h.r.Snapshot()
	if !out.ended || out.fill == nil || out.fill.ended || out.fill.remaining == 0 {
		t.Fatalf("want the pending pass ended and the backfill mid-way: %+v", out)
	}
	if snap.Settled || snap.Backlog != out.fill.remaining {
		t.Fatalf("backlog %d, want the backfill's %d rows still to examine", snap.Backlog, out.fill.remaining)
	}
	for i := 0; i < 5 && !h.r.Snapshot().Settled; i++ {
		h.cycle()
	}
	if snap := h.r.Snapshot(); !snap.Settled || snap.Backlog != 0 {
		t.Fatalf("the backfill settled with backlog %d: %+v", snap.Backlog, snap)
	}
}
