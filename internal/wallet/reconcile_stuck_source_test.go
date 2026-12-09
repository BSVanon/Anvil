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

// passesNeverStuck runs full passes three hours apart, so the fourth ends
// past the stuck streak and age, and fails unless each ends with the one row
// unsettled, none stuck and repair active. ok checks each cycle's counts;
// fill weighs the backfill's pass instead of the pending pass.
func (h *reconcileHarness) passesNeverStuck(fill bool, ok func(ReconcileCounts) bool) {
	h.t.Helper()
	start := time.Now()
	for pass := 0; pass < 4; pass++ {
		h.clockAll(start, 3*pass)
		out := h.cycle()
		ended := out.ended
		if fill {
			ended = out.fill != nil && out.fill.ended
		}
		if !ended || !ok(out.counts) {
			h.t.Fatalf("pass %d: %+v", pass, out.counts)
		}
		snap := h.r.Snapshot()
		stuck, unsettled := snap.Stuck, snap.LastPassUnsettled
		if fill {
			stuck, unsettled = snap.BackfillStuck, snap.BackfillUnsettled
		}
		if snap.Settled || !snap.RepairActive() || stuck != 0 || unsettled != 1 {
			h.t.Fatalf("pass %d: a row with a faulted lookup that never answered reads as done: %+v", pass, snap)
		}
	}
}

// TestReconcileOneInputsAnswerNeverMasksAnothersFault (W02 B1): an answer
// about one input of a row is no evidence about another. Row A has two
// inputs: the spend check of one answers unspent, the other's faults on
// every pass, and A's probe answers. The faulted input may be spent by a
// conflict at the conflict depth, which would leave A's change a phantom,
// so A never turns stuck: four full passes over nine hours leave it
// unsettled and repair active.
func TestReconcileOneInputsAnswerNeverMasksAnothersFault(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	good, bad := randomOutpoint(764), randomOutpoint(765)
	h.spends.unspent(good.key()) // bad has no answer: a spend fault
	A := h.addPending(h.spendTx(good, bad), wdk.TxStatusUnproven)
	h.ev.set(A, arcNotFound(), wocNotFound())
	h.passesNeverStuck(false, func(c ReconcileCounts) bool { return c.Errors == 1 })
}

// TestReconcileOneConflictsProofNeverMasksAnothersFault is B1's proof twin.
// Row A's two inputs are each spent by a confirmed transaction: the proof
// of the first spender answers (one confirmation), the proof of the second
// faults on every pass. An answer about one conflict's proof is no evidence
// about another's, so A never turns stuck.
func TestReconcileOneConflictsProofNeverMasksAnothersFault(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	a, b := randomOutpoint(766), randomOutpoint(767)
	h.spends.spentBy(a.key(), h.mineConflict(1), true)
	h.spends.spentBy(b.key(), randomOutpoint(768).txid, true) // no proof served: a proof fault
	A := h.addPending(h.spendTx(a, b), wdk.TxStatusUnproven)
	h.ev.set(A, arcNotFound(), wocNotFound())
	h.passesNeverStuck(false, func(c ReconcileCounts) bool { return c.Errors == 1 })
}

// TestReconcileBackfillOneInputsAnswerNeverMasksAnothersFault is B1's
// backfill twin: a failed T with no record and listed change, one input
// verified unspent and the other's spend check faulting on every pass. T
// never turns stuck, its change stays listed, and repair stays active.
func TestReconcileBackfillOneInputsAnswerNeverMasksAnothersFault(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	good, bad := randomOutpoint(769), randomOutpoint(770)
	h.spends.unspent(good.key())
	T := h.addFailed(h.spendTx(good, bad))
	change := h.addOutput(T, 0, "default", true)
	h.ev.set(T, arcNotFound(), wocNotFound())
	h.passesNeverStuck(true, func(c ReconcileCounts) bool { return c.FailedUnproven == 1 && c.BackfillExamined == 1 })
	if !h.listed(change) || h.relinquishCalls() != 0 {
		t.Fatal("a faulted backfill row's change must stay listed")
	}
}

// TestReconcileRowWhoseFaultsLaterAnswerCanTurnStuck: stuck stays reachable
// for a row that faulted. Both spend checks of row A's inputs fault on the
// first two passes; on the third both answer, one unspent and one spent by
// an unconfirmed transaction, which leaves A waiting on a shallow conflict,
// a cause of its own. Its streak spans the faulted passes: three full
// passes over six hours count A stuck and settle the wallet.
func TestReconcileRowWhoseFaultsLaterAnswerCanTurnStuck(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	a, b := randomOutpoint(771), randomOutpoint(772)
	A := h.addPending(h.spendTx(a, b), wdk.TxStatusUnproven)
	h.ev.set(A, arcNotFound(), wocNotFound())
	start := time.Now()
	for pass := 0; pass < 3; pass++ {
		if pass == 2 {
			h.spends.unspent(a.key())
			h.spends.spentBy(b.key(), randomOutpoint(773).txid, false)
		}
		h.clockAll(start, 3*pass)
		out := h.cycle()
		if want := pass == 2; !out.ended || (out.counts.WaitingShallow == 1) != want || (out.counts.Errors == 1) == want {
			t.Fatalf("pass %d: %+v", pass, out.counts)
		}
		if snap := h.r.Snapshot(); pass < 2 && (snap.Settled || snap.Stuck != 0) {
			t.Fatalf("pass %d: %+v", pass, snap)
		}
	}
	snap := h.r.Snapshot()
	if !snap.Settled || snap.RepairActive() || snap.Stuck != 1 {
		t.Fatalf("a row unsettled for its own cause after faulted passes can turn stuck: %+v", snap)
	}
}
