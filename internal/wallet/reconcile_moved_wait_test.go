package wallet

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// onlyWaiting reports whether rows is exactly one row, left waiting: a cause
// that is the node's (the chain moved, or local headers lag), never stuck.
func onlyWaiting(rows []unsettledRow) bool {
	return len(rows) == 1 && rows[0].waiting && !rows[0].upstream
}

// TestReconcileMovedConflictIsNeverStuck: a write skipped because the
// conflict's block no longer held (conflict_moved) says nothing about the
// row. It is not an error, the row is left waiting, and however many passes
// it repeats it never turns stuck, so the wallet stays unsettled and the
// outputs stay listed until a later cycle decides on fresh evidence.
func TestReconcileMovedConflictIsNeverStuck(t *testing.T) {
	t.Run("pending verdict", func(t *testing.T) {
		h := newReconcileHarness(t, ReconcileConfig{})
		coin := randomOutpoint(790)
		height := h.svc.headerStore.Tip() + 1
		h.spends.spentBy(coin.key(), h.mineConflict(6), true)
		T := h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
		move := once(func() { h.orphan(height) })
		h.hooked().onSet = func(key string) {
			if key == reconcileCursorKey {
				move()
			}
		}
		out := h.cycle()
		if out.counts.ConflictMoved != 1 || out.counts.Errors != 0 || !onlyWaiting(out.unsettled) {
			t.Fatalf("counts %+v unsettled %+v", out.counts, out.unsettled)
		}
		if h.store.status(T) != wdk.TxStatusUnproven {
			t.Fatalf("status %s", h.store.status(T))
		}
	})
	t.Run("backfill record", func(t *testing.T) {
		h := newReconcileHarness(t, ReconcileConfig{})
		coin := randomOutpoint(791)
		height := h.svc.headerStore.Tip() + 1
		h.spends.spentBy(coin.key(), h.mineConflict(6), true)
		T := h.addFailed(h.spendTx(coin))
		change := h.addOutput(T, 0, "default", true)
		move := once(func() { h.orphan(height) })
		h.hooked().onSet = func(key string) {
			if strings.HasPrefix(key, reconcileDeadPrefix) {
				move()
			}
		}
		out := h.cycle()
		if out.fill == nil || out.counts.ConflictMoved != 1 || !onlyWaiting(out.fill.unsettled) || !h.listed(change) {
			t.Fatalf("counts %+v fill %+v listed %v", out.counts, out.fill, h.listed(change))
		}
	})
	t.Run("recorded row, conflict too shallow, three passes", func(t *testing.T) {
		h := newReconcileHarness(t, ReconcileConfig{})
		T := h.addFailed(h.spendTx(randomOutpoint(792)))
		if err := writeDeadRecord(context.Background(), h.store, T, DeadTxRecord{Root: h.mineConflict(3), Depth: 6}); err != nil {
			t.Fatal(err)
		}
		change := h.addOutput(T, 0, "default", true)
		start := time.Now()
		for pass := 0; pass < 3; pass++ {
			h.clockAll(start, 3*pass)
			out := h.cycle()
			if out.counts.ConflictMoved != 1 || out.counts.BackfillErrors != 0 || out.fill == nil || !onlyWaiting(out.fill.unsettled) {
				t.Fatalf("pass %d: counts %+v fill %+v", pass, out.counts, out.fill)
			}
		}
		snap := h.r.Snapshot()
		if snap.Settled || !snap.RepairActive() || snap.BackfillStuck != 0 || snap.BackfillUnsettled != 1 || !h.listed(change) {
			t.Fatalf("a moved conflict must keep the wallet unsettled, never stuck: %+v listed %v", snap, h.listed(change))
		}
	})
}

// TestReconcilePassWaitingFoldsOverThePass: a row left waiting in any cycle
// of a pass is not stuckable for that pass, even if another cycle of the
// same pass left it unsettled for a cause of its own.
func TestReconcilePassWaitingFoldsOverThePass(t *testing.T) {
	for _, order := range [][2]unsettledRow{
		{{id: 7, waiting: true}, {id: 7}},
		{{id: 7}, {id: 7, waiting: true}},
	} {
		var p reconcilePass
		p.note(cycleOutcome{started: true, unsettled: []unsettledRow{order[0]}})
		p.note(cycleOutcome{unsettled: []unsettledRow{order[1]}})
		if row := p.rows[7]; !row.waiting || row.stuckable() {
			t.Fatalf("order %+v: row %+v", order, row)
		}
	}
	var p reconcilePass
	p.note(cycleOutcome{started: true, unsettled: []unsettledRow{{id: 8}}})
	if !p.rows[8].stuckable() {
		t.Fatal("a row unsettled for its own cause stays stuckable")
	}
}
