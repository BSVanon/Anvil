package wallet

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// TestReconcileConflictFailsTAndItsChild is rows 5 and 6: T's input is spent
// by X mined at the conflict depth, so T fails; C spends T's output, so C
// fails after T, with T named as its dead ancestor.
func TestReconcileConflictFailsTAndItsChild(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	coin := randomOutpoint(1)
	tx := h.spendTx(coin)
	T := h.addPending(tx, wdk.TxStatusUnproven)
	C := h.addPending(h.spendTx(outpoint{txid: T}), wdk.TxStatusUnproven)
	X := h.mineConflict(6)
	h.spends.spentBy(coin.key(), X, true)
	var mu sync.Mutex
	told := map[string]DeadTxRecord{}
	h.r.setDeadHandler(func(_ context.Context, txid string, record DeadTxRecord) {
		mu.Lock()
		told[txid] = record
		mu.Unlock()
	})

	out := h.cycle()
	if h.store.status(T) != wdk.TxStatusFailed || h.store.status(C) != wdk.TxStatusFailed {
		t.Fatalf("T=%s C=%s, want both failed", h.store.status(T), h.store.status(C))
	}
	if out.counts.FailedConflict != 1 || out.counts.FailedAncestry != 1 || out.counts.Errors != 0 {
		t.Fatalf("counts = %+v", out.counts)
	}
	for _, ev := range h.store.events {
		if ev.Status == reconcileStatusDoubleSpend && (len(ev.CompetingTxs) != 1 || ev.CompetingTxs[0] != X) {
			t.Fatalf("double-spend event %+v, want competing %s", ev, X)
		}
	}
	record, err := readDeadRecord(context.Background(), h.store, C)
	if err != nil || record == nil || record.Root != X || record.Ancestor != T {
		t.Fatalf("child record %+v, %v", record, err)
	}
	if told[T].Root != X || told[C].Ancestor != T {
		t.Fatalf("dead handler told %+v", told)
	}
	if detail, ok := h.r.cache.StatusFor(strings.ToUpper(T)); !ok || detail.Status != wdk.ResultStatusForTxIDNotFound.String() {
		t.Fatalf("cache answer for a dead T = %+v, %v", detail, ok)
	}
	snap := h.r.Snapshot()
	if snap.Verified || !snap.RepairActive() {
		t.Fatalf("a pass that failed transactions is not verified: %+v", snap)
	}
	h.cycle()
	if snap := h.r.Snapshot(); !snap.Verified || snap.Backlog != 0 || snap.RepairActive() {
		t.Fatalf("a clean pass verifies the wallet: %+v", snap)
	}
}

// TestReconcileShallowConflictLeavesT is depth D-1: one confirmation short of
// the conflict depth, T is left alone (row 7).
func TestReconcileShallowConflictLeavesT(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{ConflictDepth: 6})
	coin := randomOutpoint(2)
	T := h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
	h.spends.spentBy(coin.key(), h.mineConflict(5), true)
	out := h.cycle()
	if h.store.status(T) != wdk.TxStatusUnproven || len(h.store.events) != 0 || out.counts.WaitingShallow != 1 {
		t.Fatalf("status=%s events=%d counts=%+v", h.store.status(T), len(h.store.events), out.counts)
	}
}

// TestReconcileSpendBySelfIsNotAConflict is X = T: an input spent on chain by
// T itself, whatever the txid's case, is row 3, never a failure.
func TestReconcileSpendBySelfIsNotAConflict(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	coin := randomOutpoint(3)
	T := h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
	h.mineConflict(9)
	h.spends.spentBy(coin.key(), strings.ToUpper(T), true)
	out := h.cycle()
	if h.store.status(T) != wdk.TxStatusUnproven || len(h.store.events) != 0 || out.counts.Self != 1 {
		t.Fatalf("status=%s events=%d counts=%+v", h.store.status(T), len(h.store.events), out.counts)
	}
	if detail, ok := h.r.cache.StatusFor(T); !ok || detail.Status != wdk.ResultStatusForTxIDKnown.String() {
		t.Fatalf("cache answer for a self-spent T = %+v, %v", detail, ok)
	}
}

// TestReconcileRejectedIsNotSeen: ARC's REJECTED is not a sighting, so a
// CONFLICT-D T is failed; a real sighting next to CONFLICT-D is a counted
// contradiction instead, and T is left alone.
func TestReconcileRejectedIsNotSeen(t *testing.T) {
	for _, tc := range []struct {
		status string
		failed bool
	}{{"REJECTED", true}, {"SEEN_ON_NETWORK", false}} {
		t.Run(tc.status, func(t *testing.T) {
			h := newReconcileHarness(t, ReconcileConfig{})
			coin := randomOutpoint(4)
			T := h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
			h.ev.set(T, arcSaid(tc.status), wocNotFound())
			h.spends.spentBy(coin.key(), h.mineConflict(6), true)
			out := h.cycle()
			if failed := h.store.status(T) == wdk.TxStatusFailed; failed != tc.failed {
				t.Fatalf("failed=%v, want %v; counts=%+v", failed, tc.failed, out.counts)
			}
			if !tc.failed && (out.counts.Contradictions != 1 || out.counts.Errors != 1) {
				t.Fatalf("contradiction not counted: %+v", out.counts)
			}
		})
	}
}

// TestReconcileFaultsChangeNothing: an unknown spend, a probe that panics, a
// source fault, and a mined claim whose proof cannot be checked each leave T
// alone (row 10), with CONFLICT-D on another input.
func TestReconcileFaultsChangeNothing(t *testing.T) {
	cases := map[string]func(h *reconcileHarness, T string, unknown outpoint){
		"spend unknown": func(h *reconcileHarness, T string, unknown outpoint) {},
		"probe panics": func(h *reconcileHarness, T string, unknown outpoint) {
			h.spends.unspent(unknown.key())
			h.ev.probePanic = true
		},
		"source fault": func(h *reconcileHarness, T string, unknown outpoint) {
			h.spends.unspent(unknown.key())
			h.ev.set(T, arcNotFound(), sourceFault(spv.BEEFSourceWoC, "x"))
		},
		"mined without proof": func(h *reconcileHarness, T string, unknown outpoint) {
			h.spends.unspent(unknown.key())
			h.ev.set(T, arcMinedAt(99), wocNotFound())
		},
		// spendwatch answers "spent" only once the spender's script verifies;
		// a spent answer that names no verified spender is no evidence.
		"spent without a verified spender": func(h *reconcileHarness, T string, unknown outpoint) {
			h.spends.results[unknown.key()] = spendwatch.DetailedResult{Status: spendwatch.StatusSpent}
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			h := newReconcileHarness(t, ReconcileConfig{})
			coin, other := randomOutpoint(5), randomOutpoint(6)
			T := h.addPending(h.spendTx(coin, other), wdk.TxStatusUnproven)
			h.spends.spentBy(coin.key(), h.mineConflict(6), true)
			setup(h, T, other)
			out := h.cycle()
			if h.store.status(T) != wdk.TxStatusUnproven || len(h.store.events) != 0 || out.counts.Errors != 1 {
				t.Fatalf("status=%s events=%d counts=%+v", h.store.status(T), len(h.store.events), out.counts)
			}
			if _, ok := h.r.cache.StatusFor(T); ok {
				t.Fatal("a fault put a verdict in the cache")
			}
		})
	}
}

// TestReconcileProbeFaultBacksOff: after a probe fault, T is not probed again
// until its hold ends.
func TestReconcileProbeFaultBacksOff(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	T := h.addPending(h.spendTx(randomOutpoint(7)), wdk.TxStatusUnproven)
	h.ev.set(T, sourceFault(spv.BEEFSourceARC, "down"), wocNotFound())
	h.cycle()
	h.cycle()
	if probes, _ := h.ev.counts(); probes != 1 {
		t.Fatalf("probes = %d, want 1 (held after the fault)", probes)
	}
}

// TestReconcileMinedCompletes is row 2: a fetched proof that checks against
// the local headers completes T through the toolbox's MINED update.
func TestReconcileMinedCompletes(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	fx := provenFixture(t, h.svc, 777, h.svc.headerStore.Tip()+1)
	root, err := fx.path.ComputeRoot(fx.tx.TxID())
	if err != nil {
		t.Fatal(err)
	}
	height := addStatusHeader(t, h.svc, root)
	addStatusHeader(t, h.svc, root)
	T := h.addPending(fx.tx, wdk.TxStatusUnproven)
	h.ev.set(T, arcMinedAt(height), wocNotFound())
	h.ev.beef[T] = fx.beef
	out := h.cycle()
	if h.store.status(T) != wdk.TxStatusCompleted || out.counts.Mined != 1 {
		t.Fatalf("status=%s counts=%+v", h.store.status(T), out.counts)
	}
	ev := h.store.events[0]
	if ev.Status != reconcileStatusMined || ev.BlockHeight != height || ev.MerklePath == "" || ev.BlockHash == "" {
		t.Fatalf("mined event %+v", ev)
	}
	if detail, ok := h.r.cache.StatusFor(T); !ok || detail.Depth == nil || *detail.Depth != 2 {
		t.Fatalf("cache answer for a mined T = %+v, %v", detail, ok)
	}
}

// TestReconcileUnresolvedParentWaits is row 8: a child of a wallet parent
// that is still pending, or failed without the reconciler's record, waits,
// and costs no lookup.
func TestReconcileUnresolvedParentWaits(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	P := h.addPending(h.spendTx(randomOutpoint(8)), wdk.TxStatusUnproven)
	C := h.addPending(h.spendTx(outpoint{txid: P}), wdk.TxStatusUnproven)
	Q := h.addPending(h.spendTx(randomOutpoint(9)), wdk.TxStatusFailed)
	D := h.addPending(h.spendTx(outpoint{txid: Q}), wdk.TxStatusUnproven)
	out := h.cycle()
	if out.counts.WaitingParent != 2 || len(h.store.events) != 0 {
		t.Fatalf("counts=%+v events=%d", out.counts, len(h.store.events))
	}
	if probes, _ := h.ev.counts(); probes != 1 { // P only
		t.Fatalf("probes = %d, want 1", probes)
	}
	for _, txid := range []string{P, C, D} {
		if h.store.status(txid) != wdk.TxStatusUnproven {
			t.Fatalf("%s changed", txid)
		}
	}
}

// TestReconcileFailureNotAppliedChildWaits: when the toolbox does not apply
// T's failure, T's child is not failed either, and both count as errors.
func TestReconcileFailureNotAppliedChildWaits(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	coin := randomOutpoint(10)
	T := h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
	C := h.addPending(h.spendTx(outpoint{txid: T}), wdk.TxStatusUnproven)
	h.spends.spentBy(coin.key(), h.mineConflict(6), true)
	h.store.update = func(ev wdk.BroadcastStatusEvent) (bool, []wdk.TxSynchronizedStatus, error) {
		return ev.TxID == T, nil, nil // the toolbox applies nothing for T
	}
	out := h.cycle()
	if h.store.status(T) != wdk.TxStatusUnproven || h.store.status(C) != wdk.TxStatusUnproven || out.counts.Errors != 2 {
		t.Fatalf("T=%s C=%s counts=%+v", h.store.status(T), h.store.status(C), out.counts)
	}
	if h.store.eventsFor(C, reconcileStatusDoubleSpend) != 0 {
		t.Fatal("the child's failure was sent before its parent's landed")
	}
	if _, ok := h.r.cache.StatusFor(T); ok {
		t.Fatal("the cache kept an unapplied dead verdict")
	}
}

// TestReconcileBudgetLeavesTheRestForLater: a cycle stops before a T whose
// worst-case lookups no longer fit, and the cursor stays on it.
func TestReconcileBudgetLeavesTheRestForLater(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{Lookups: 5})
	for i := 0; i < 3; i++ {
		coin := randomOutpoint(20 + i)
		h.spends.unspent(coin.key())
		h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
	}
	out := h.cycle()
	if out.counts.Examined != 1 || out.counts.Lookups > 5 || out.ended {
		t.Fatalf("outcome %+v", out)
	}
	cursor, err := readCursor(context.Background(), h.store)
	if err != nil || cursor.Offset != 1 {
		t.Fatalf("cursor %+v, %v", cursor, err)
	}
}
