package wallet

import (
	"context"
	"errors"
	"testing"
)

// TestReconcileFillPageWithoutProgressFailsTheCycle is fix 3 item 1's guard
// alone: a page read that gives no row and does not end the pass, at a fixed
// cursor, stops the backfill at once. The cycle fails and counts a fault, as
// a failed page read does; it never reads the same page again.
func TestReconcileFillPageWithoutProgressFailsTheCycle(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{Batch: 1})
	coin := randomOutpoint(5400)
	h.spends.unspent(coin.key())
	h.addFailed(h.spendTx(coin))
	seek, reads := reconcileFillSeek, 0
	reconcileFillSeek = func(context.Context, reconcilePageReader, string, reconcileCursor, int64, int) (reconcilePage, error) {
		reads++
		if reads > 50 {
			return reconcilePage{}, errPageLoop
		}
		return reconcilePage{}, nil // no row, not the end
	}
	defer func() { reconcileFillSeek = seek }()
	out, err := h.r.runCycle(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	h.r.publish(out, err)
	if !errors.Is(out.fillErr, errReconcileFillStall) || reads != 1 {
		t.Fatalf("the backfill read %d pages, error %v: want one read and the stall error", reads, out.fillErr)
	}
	snap := h.r.Snapshot()
	if !snap.LastCycleFailed || h.r.faults != 1 || snap.Cycle.BackfillExamined != 0 {
		t.Fatalf("the stalled cycle: failed %v, faults %d, examined %d", snap.LastCycleFailed, h.r.faults,
			snap.Cycle.BackfillExamined)
	}
	if cursor, err := readCursorAt(context.Background(), h.store, reconcileFillCursorKey); err != nil || cursor.LastID != 0 {
		t.Fatalf("cursor %+v (%v), want it unmoved", cursor, err)
	}
}
