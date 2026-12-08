package wallet

import (
	"context"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// reconcileMinLookups mirrors the config package's minimum for
// wallet.reconcile_lookups.
const reconcileMinLookups = 5

// TestReconcileMinimumBudgetExaminesEveryRowKind: at the minimum lookup
// budget one cycle examines a one-input pending row whose conflict is not
// yet read, a funding sweep, and a failed row whose dead record names a
// direct conflict not yet read.
func TestReconcileMinimumBudgetExaminesEveryRowKind(t *testing.T) {
	t.Run("one-input row", func(t *testing.T) {
		h := newReconcileHarness(t, ReconcileConfig{Lookups: reconcileMinLookups})
		coin := randomOutpoint(770)
		h.spends.spentBy(coin.key(), h.mineConflict(6), true)
		T := h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
		if out := h.cycle(); out.counts.FailedConflict != 1 || out.counts.LookupShort+out.counts.TooWide != 0 {
			t.Fatalf("counts %+v", out.counts)
		}
		if h.store.status(T) != wdk.TxStatusFailed {
			t.Fatalf("status %s", h.store.status(T))
		}
	})
	t.Run("funding sweep", func(t *testing.T) {
		svc, network := tmpServicesWithARC(t)
		h := newReconcileHarnessOn(t, ReconcileConfig{Lookups: reconcileMinLookups}, svc)
		source := sweepSource(5100)
		h.spends.unspent(outpoint{txid: source.TxID().String()}.key())
		sweep := h.addSweep(source)
		if out := h.cycle(); out.counts.Swept != 1 || out.counts.LookupShort+out.counts.TooWide != 0 || network.posts(sweep) != 1 {
			t.Fatalf("counts %+v posts %d", out.counts, network.posts(sweep))
		}
	})
	t.Run("recorded backfill row", func(t *testing.T) {
		h := newReconcileHarness(t, ReconcileConfig{Lookups: reconcileMinLookups})
		T := h.addFailed(h.spendTx(randomOutpoint(771)))
		if err := writeDeadRecord(context.Background(), h.store, T, DeadTxRecord{Root: h.mineConflict(6), Depth: 6}); err != nil {
			t.Fatal(err)
		}
		change := h.addOutput(T, 0, "default", true)
		if out := h.cycle(); out.counts.Relinquished != 1 || out.counts.LookupShort+out.counts.TooWide != 0 || h.listed(change) {
			t.Fatalf("counts %+v listed %v", out.counts, h.listed(change))
		}
	})
}

// TestReconcileShortBudgetIsNeverTooWideOrStuck: below the minimum, a row
// that is not wide but does not fit a whole cycle's budget is counted
// lookup_short, not too_wide; it keeps the wallet unsettled and never turns
// stuck, however many passes. That holds for a funding sweep in the pending
// pass and for a recorded row in the backfill.
func TestReconcileShortBudgetIsNeverTooWideOrStuck(t *testing.T) {
	t.Run("funding sweep", func(t *testing.T) {
		svc, network := tmpServicesWithARC(t)
		h := newReconcileHarnessOn(t, ReconcileConfig{Lookups: reconcileMinLookups - 1}, svc)
		source := sweepSource(5200)
		h.spends.unspent(outpoint{txid: source.TxID().String()}.key())
		h.addSweep(source)
		start := time.Now()
		for pass := 0; pass < 3; pass++ {
			h.clockAll(start, 3*pass)
			if out := h.cycle(); out.counts.LookupShort != 1 || out.counts.TooWide != 0 || out.counts.Swept != 0 {
				t.Fatalf("pass %d: counts %+v", pass, out.counts)
			}
		}
		if snap := h.r.Snapshot(); snap.Settled || !snap.RepairActive() || snap.Stuck != 0 || network.total() != 0 {
			t.Fatalf("a row short of budget must keep the wallet unsettled: %+v", snap)
		}
	})
	t.Run("recorded backfill row", func(t *testing.T) {
		h := newReconcileHarness(t, ReconcileConfig{Lookups: 2})
		T := h.addFailed(h.spendTx(randomOutpoint(772)))
		if err := writeDeadRecord(context.Background(), h.store, T, DeadTxRecord{Root: h.mineConflict(6), Depth: 6}); err != nil {
			t.Fatal(err)
		}
		change := h.addOutput(T, 0, "default", true)
		start := time.Now()
		for pass := 0; pass < 3; pass++ {
			h.clockAll(start, 3*pass)
			if out := h.cycle(); out.counts.LookupShort != 1 || out.counts.TooWide != 0 {
				t.Fatalf("pass %d: counts %+v", pass, out.counts)
			}
		}
		if snap := h.r.Snapshot(); snap.Settled || !snap.RepairActive() || snap.BackfillStuck != 0 || !h.listed(change) {
			t.Fatalf("a recorded row short of budget must keep the wallet unsettled: %+v", snap)
		}
	})
}
