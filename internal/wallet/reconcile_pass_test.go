package wallet

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// clock sets the reconciler's time to start plus the hours given.
func (h *reconcileHarness) clock(start time.Time, hours int) {
	now := start.Add(time.Duration(hours) * time.Hour)
	h.r.now = func() time.Time { return now }
}

// TestReconcileOutageNeverSettles is R-C: when every probe faults for a
// whole first pass, the pass does not settle the wallet and repair stays
// active; passes that keep getting no usable upstream answer never mark
// those rows stuck, however many and however long.
func TestReconcileOutageNeverSettles(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	for i := 0; i < 3; i++ {
		coin := randomOutpoint(700 + i)
		h.spends.unspent(coin.key())
		txid := h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
		h.ev.set(txid, sourceFault(spv.BEEFSourceARC, "unavailable"), sourceFault(spv.BEEFSourceWoC, "unavailable"))
	}
	start := time.Now()
	for pass := 0; pass < 6; pass++ {
		h.clock(start, 3*pass)
		out := h.cycle()
		snap := h.r.Snapshot()
		if !out.ended || out.counts.Errors != 3 {
			t.Fatalf("pass %d: %+v", pass, out.counts)
		}
		if snap.Settled || !snap.RepairActive() || snap.Stuck != 0 || snap.LastPassUnsettled != 3 || snap.Backlog == 0 {
			t.Fatalf("pass %d reads as done: %+v", pass, snap)
		}
	}
}

// TestReconcileStuckRowStopsHoldingTheWallet is R-C: a row that errors for
// a local reason on three full passes in a row, spanning six hours, is
// counted stuck, shown in the snapshot, and no longer keeps the wallet
// unsettled.
func TestReconcileStuckRowStopsHoldingTheWallet(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	coin := randomOutpoint(720)
	h.spends.unspent(coin.key())
	h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
	broken := randomOutpoint(721).txid // no stored transaction: a local error
	h.store.add(&entity.Transaction{Status: wdk.TxStatusUnproven, TxID: &broken, CreatedAt: time.Now().Add(-time.Hour)}, nil)
	start := time.Now()
	for pass := 0; pass < 3; pass++ {
		h.clock(start, 3*pass)
		if out := h.cycle(); !out.ended || out.counts.Errors != 1 || out.counts.Unknown != 1 {
			t.Fatalf("pass %d: %+v", pass, out.counts)
		}
		snap := h.r.Snapshot()
		if pass < 2 && (snap.Settled || !snap.RepairActive() || snap.Stuck != 0) {
			t.Fatalf("pass %d settled early: %+v", pass, snap)
		}
	}
	snap := h.r.Snapshot()
	if !snap.Settled || snap.RepairActive() || snap.Stuck != 1 || snap.LastPassUnsettled != 1 || snap.Backlog != 0 {
		t.Fatalf("a stuck row must stop holding the wallet and show: %+v", snap)
	}
	if snap.PassesCompleted != 3 {
		t.Fatalf("passes %d, want 3", snap.PassesCompleted)
	}
}

// TestReconcileTooWideRowIsNeverFailed: a row whose worst case needs more
// lookups than a whole cycle's budget is counted too wide and left alone,
// even when one of its coins is spent by a mined conflict.
func TestReconcileTooWideRowIsNeverFailed(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{Lookups: 5})
	a, b := randomOutpoint(730), randomOutpoint(731)
	h.spends.spentBy(a.key(), h.mineConflict(6), true)
	h.spends.unspent(b.key())
	T := h.addPending(h.spendTx(a, b), wdk.TxStatusUnproven) // needs 2 + 2*2 = 6 lookups
	out := h.cycle()
	if out.counts.TooWide != 1 || out.counts.FailedConflict != 0 || out.counts.Lookups != 0 || !out.ended {
		t.Fatalf("counts %+v", out.counts)
	}
	if h.store.status(T) != wdk.TxStatusUnproven || len(h.store.events) != 0 {
		t.Fatal("a too-wide row must never be failed for being too wide")
	}
	if snap := h.r.Snapshot(); snap.Settled || snap.LastPassUnsettled != 1 {
		t.Fatalf("a too-wide row keeps the pass unsettled: %+v", snap)
	}
}

// TestReconcileHandlerPanicAfterTheFailureCountsAsApplied: the dead-tx
// handler is told after the failure landed; its panic changes nothing about
// the verdict, which is counted applied, and the panic is counted.
func TestReconcileHandlerPanicAfterTheFailureCountsAsApplied(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	coin := randomOutpoint(740)
	T := h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
	h.spends.spentBy(coin.key(), h.mineConflict(6), true)
	h.r.setDeadHandler(func(context.Context, string, DeadTxRecord) { panic("handler exploded") })
	out, err := h.r.safeCycle(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if c := out.counts; c.FailedConflict != 1 || c.HandlerPanics != 1 || c.Errors != 0 || h.store.status(T) != wdk.TxStatusFailed {
		t.Fatalf("counts %+v status %s", c, h.store.status(T))
	}
}

// TestReconcileCycleLineIsThrottled: a cycle that changes nothing and ends a
// pass like the last one is logged at debug; such a line comes back at info
// at most once an hour, and a change is logged at info at once.
func TestReconcileCycleLineIsThrottled(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	logs := &lockedBuffer{}
	h.r.logger = slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelInfo}))
	coin := randomOutpoint(750)
	h.spends.unspent(coin.key())
	h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
	lines := func() int { return strings.Count(logs.String(), "wallet reconcile cycle") }
	start := time.Now()
	ctx := context.Background()
	for minute := 0; minute < 5; minute++ {
		now := start.Add(time.Duration(minute) * time.Minute)
		h.r.now = func() time.Time { return now }
		h.r.cycle(ctx)
	}
	if lines() != 1 {
		t.Fatalf("%d info lines for five like cycles, want 1:\n%s", lines(), logs.String())
	}
	h.clock(start, 2)
	h.r.cycle(ctx)
	if lines() != 2 {
		t.Fatalf("%d info lines, want the hourly one too", lines())
	}
	other := randomOutpoint(751)
	h.addPending(h.spendTx(other), wdk.TxStatusUnproven)
	h.spends.spentBy(other.key(), h.mineConflict(6), true)
	h.r.cycle(ctx)
	if lines() != 3 {
		t.Fatalf("%d info lines; a failure must be logged at once", lines())
	}
	requireNo64Hex(t, logs.String())
}

// TestReconcileMixedRowsStayBounded: over rows of every kind, every cycle
// examines at most a batch, takes at most its lookup budget, and makes at
// most that many upstream calls; the passes fail exactly the dead rows and
// then settle the wallet.
func TestReconcileMixedRowsStayBounded(t *testing.T) {
	const batch, lookups = 7, 9
	h := newReconcileHarness(t, ReconcileConfig{Batch: batch, Lookups: lookups, MinAge: 30 * time.Minute})
	X := h.mineConflict(6)
	var dead, kept []string
	var last, conflict string
	for i := 0; i < 42; i++ {
		coin := randomOutpoint(760 + i)
		switch i % 6 {
		case 0: // row 9
			h.spends.unspent(coin.key())
			last = h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
			kept = append(kept, last)
		case 1: // conflict
			h.spends.spentBy(coin.key(), X, true)
			conflict = h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
			dead = append(dead, conflict)
		case 2: // a dead descendant
			dead = append(dead, h.addPending(h.spendTx(outpoint{txid: conflict}), wdk.TxStatusUnproven))
		case 3: // young
			txid := h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
			h.store.mu.Lock()
			h.store.rows[len(h.store.rows)-1].CreatedAt = time.Now()
			h.store.mu.Unlock()
			kept = append(kept, txid)
		case 4: // seen
			h.spends.unspent(coin.key())
			txid := h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
			h.ev.set(txid, arcSaid("SEEN_ON_NETWORK"), wocNotFound())
			kept = append(kept, txid)
		case 5: // waiting on a pending wallet parent
			kept = append(kept, h.addPending(h.spendTx(outpoint{txid: last}), wdk.TxStatusUnproven))
		}
	}
	upstream := func() int {
		h.ev.mu.Lock()
		defer h.ev.mu.Unlock()
		h.spends.mu.Lock()
		defer h.spends.mu.Unlock()
		return h.ev.probes + h.ev.fetches + h.spends.calls + h.spends.freshCalls
	}
	for cycle := 0; cycle < 60 && !h.r.Snapshot().Settled; cycle++ {
		before := upstream()
		out := h.cycle()
		if out.counts.Examined > batch || out.counts.Lookups > lookups || upstream()-before > lookups {
			t.Fatalf("cycle %d out of bounds: %+v, %d upstream calls", cycle, out.counts, upstream()-before)
		}
	}
	if !h.r.Snapshot().Settled {
		t.Fatalf("never settled: %+v", h.r.Snapshot())
	}
	for _, txid := range dead {
		if h.store.status(txid) != wdk.TxStatusFailed {
			t.Fatalf("a dead row is %s", h.store.status(txid))
		}
	}
	for _, txid := range kept {
		if h.store.status(txid) != wdk.TxStatusUnproven {
			t.Fatalf("a live row is %s", h.store.status(txid))
		}
	}
}
