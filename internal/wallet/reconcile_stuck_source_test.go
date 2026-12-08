package wallet

import (
	"context"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// clockAll sets the reconciler's time and its backoff's to start plus the
// hours given, so holds end as the passes' clock moves.
func (h *reconcileHarness) clockAll(start time.Time, hours int) {
	h.clock(start, hours)
	h.r.backoff.now = h.r.now
}

// TestReconcilePartialOutageNeverMarksAFaultedRowStuck: one source down for
// one row while another row gets usable answers. Row A's probe faults every
// pass (one source fails, the other answers not found), row B is seen. A
// usable answer for B is no evidence for A: three full passes over six hours
// leave A unsettled and not stuck, and repair stays active.
func TestReconcilePartialOutageNeverMarksAFaultedRowStuck(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	a, b := randomOutpoint(760), randomOutpoint(761)
	h.spends.unspent(a.key())
	h.spends.unspent(b.key())
	A := h.addPending(h.spendTx(a), wdk.TxStatusUnproven)
	h.ev.set(A, sourceFault(spv.BEEFSourceARC, "unavailable"), wocNotFound())
	B := h.addPending(h.spendTx(b), wdk.TxStatusUnproven)
	h.ev.set(B, arcSaid("SEEN_ON_NETWORK"))
	start := time.Now()
	for pass := 0; pass < 3; pass++ {
		h.clockAll(start, 3*pass)
		out := h.cycle()
		if !out.ended || out.counts.Errors != 1 || out.counts.Seen != 1 {
			t.Fatalf("pass %d: %+v", pass, out.counts)
		}
		snap := h.r.Snapshot()
		if snap.Settled || !snap.RepairActive() || snap.Stuck != 0 || snap.LastPassUnsettled != 1 {
			t.Fatalf("pass %d: a row with no answer of its own reads as done: %+v", pass, snap)
		}
	}
}

// TestReconcileBackfillPartialOutageNeverMarksAFaultedRowStuck is the
// backfill's twin: a failed T1 with a dead record and listed change whose
// probe faults every pass, next to a failed T2 that gets usable answers
// every pass. T1 never turns stuck, its change stays listed, and repair
// stays active.
func TestReconcileBackfillPartialOutageNeverMarksAFaultedRowStuck(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	T1 := h.addFailed(h.spendTx(randomOutpoint(762)))
	if err := writeDeadRecord(context.Background(), h.store, T1, DeadTxRecord{Root: h.mineConflict(6), Depth: 6}); err != nil {
		t.Fatal(err)
	}
	change := h.addOutput(T1, 0, "default", true)
	h.ev.set(T1, sourceFault(spv.BEEFSourceARC, "unavailable"), wocNotFound())
	coin := randomOutpoint(763)
	h.spends.unspent(coin.key())
	T2 := h.addFailed(h.spendTx(coin))
	h.addOutput(T2, 0, "default", true)
	h.ev.set(T2, arcNotFound(), wocNotFound())
	start := time.Now()
	for pass := 0; pass < 3; pass++ {
		h.clockAll(start, 3*pass)
		out := h.cycle()
		if out.fill == nil || !out.fill.ended || out.counts.BackfillErrors != 1 || out.counts.FailedUnproven != 1 {
			t.Fatalf("pass %d: %+v", pass, out.counts)
		}
		snap := h.r.Snapshot()
		if snap.Settled || !snap.RepairActive() || snap.BackfillStuck != 0 || snap.BackfillUnsettled != 1 {
			t.Fatalf("pass %d: a backfill row with no answer of its own reads as done: %+v", pass, snap)
		}
	}
	if !h.listed(change) || h.relinquishCalls() != 0 {
		t.Fatal("a faulted backfill row's change must stay listed")
	}
}

// TestReconcileRowWithItsOwnAnswersCanTurnStuck: the stuck rule's escape
// still works for a row that got usable answers of its own from every
// source that faulted for it. Row A has two inputs: one spend check faults
// every pass, the other answers, and its probe answers. Three full passes
// over six hours count A stuck and settle the wallet.
func TestReconcileRowWithItsOwnAnswersCanTurnStuck(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	good, bad := randomOutpoint(764), randomOutpoint(765)
	h.spends.unspent(good.key()) // bad has no answer: a spend fault
	A := h.addPending(h.spendTx(good, bad), wdk.TxStatusUnproven)
	h.ev.set(A, arcNotFound(), wocNotFound())
	start := time.Now()
	for pass := 0; pass < 3; pass++ {
		h.clockAll(start, 3*pass)
		if out := h.cycle(); !out.ended || out.counts.Errors != 1 {
			t.Fatalf("pass %d: %+v", pass, out.counts)
		}
	}
	snap := h.r.Snapshot()
	if !snap.Settled || snap.RepairActive() || snap.Stuck != 1 {
		t.Fatalf("a row with answers of its own from every faulted source can turn stuck: %+v", snap)
	}
}
