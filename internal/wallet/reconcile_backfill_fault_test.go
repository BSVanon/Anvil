package wallet

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/spv"
)

// TestReconcileBackfillFaultReleasesNothing: a fault on the backfill's way to
// a relinquish is that row's error, and nothing is released. A failed T
// with a dead record naming a direct conflict X: X that cannot be read (R-L
// cannot be checked), a probe of T that faults, or a stored proof of T that
// cannot be used. A failed T proven dead with no record: the record cannot
// be written. Each leaves T's output listed, makes no call, sends no status
// update, and keeps the wallet unsettled. The control, every read clean,
// releases the output.
func TestReconcileBackfillFaultReleasesNothing(t *testing.T) {
	type setup func(h *reconcileHarness) (T string, recorded bool)
	recordedOn := func(h *reconcileHarness, X string) string {
		h.t.Helper()
		T := h.addFailed(h.spendTx(randomOutpoint(31)))
		if err := writeDeadRecord(context.Background(), h.store, T, DeadTxRecord{Root: X, Depth: 6}); err != nil {
			h.t.Fatal(err)
		}
		return T
	}
	cases := map[string]setup{
		"recorded, conflict unreadable": func(h *reconcileHarness) (string, bool) {
			return recordedOn(h, randomOutpoint(98).txid), true // no proof of X anywhere
		},
		"recorded, probe fault": func(h *reconcileHarness) (string, bool) {
			T := recordedOn(h, h.mineConflict(6))
			h.ev.set(T, sourceFault(spv.BEEFSourceARC, "down"), sourceFault(spv.BEEFSourceWoC, "down"))
			return T, true
		},
		"recorded, stored proof unusable": func(h *reconcileHarness) (string, bool) {
			X := h.mineConflict(6)
			fx := provenFixture(h.t, h.svc, 779, h.svc.headerStore.Tip()+1) // above the tip: unusable
			storeStatusBEEF(h.t, h.svc, fx.beef)
			T := h.addFailed(fx.tx)
			if err := writeDeadRecord(context.Background(), h.store, T, DeadTxRecord{Root: X, Depth: 6}); err != nil {
				h.t.Fatal(err)
			}
			return T, true
		},
		"proven, record not written": func(h *reconcileHarness) (string, bool) {
			coin := randomOutpoint(32)
			T := h.addFailed(h.spendTx(coin))
			h.spends.spentBy(coin.key(), h.mineConflict(6), true)
			h.store.setFail = func(key string) error {
				if strings.HasPrefix(key, reconcileDeadPrefix) {
					return errors.New("disk full")
				}
				return nil
			}
			return T, false
		},
		"control: recorded, every read clean": func(h *reconcileHarness) (string, bool) {
			return recordedOn(h, h.mineConflict(6)), true
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			h := newReconcileHarness(t, ReconcileConfig{})
			T, recorded := setup(h)
			change := h.addOutput(T, 0, "default", true)
			out := h.cycle()
			if strings.HasPrefix(name, "control") {
				if out.counts.Relinquished != 1 || h.listed(change) || out.counts.BackfillErrors != 0 {
					t.Fatalf("counts=%+v listed=%v", out.counts, h.listed(change))
				}
				return
			}
			if out.counts.BackfillErrors != 1 || out.counts.Relinquished != 0 || h.relinquishCalls() != 0 || !h.listed(change) {
				t.Fatalf("counts=%+v calls=%d listed=%v", out.counts, h.relinquishCalls(), h.listed(change))
			}
			if records := h.kvWithPrefix(reconcileDeadPrefix); len(records) != map[bool]int{false: 0, true: 1}[recorded] {
				t.Fatalf("records %v", records)
			}
			if len(h.store.events) != 0 {
				t.Fatalf("status updates sent: %+v", h.store.events)
			}
			if snap := h.r.Snapshot(); snap.Settled || snap.BackfillUnsettled != 1 {
				t.Fatalf("a faulted row settled the wallet: %+v", snap)
			}
		})
	}
}

// TestReconcileTwinCheckFailsClosed: the pending pass's R-L check on a
// CONFLICT-D. X that was not read, whose read faulted, or that came back
// with no transaction is an error, never the conflict; X that is T's
// malleated twin is row 12; any other X leaves the conflict standing.
func TestReconcileTwinCheckFailsClosed(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	tx := h.spendTx(randomOutpoint(33))
	other := h.spendTx(randomOutpoint(34))
	it := &reconcileItem{tx: tx, txid: tx.TxID().String()}
	decision := reconcileDecision{row: rowConflict, competing: "x", depth: 6}
	cases := map[string]struct {
		facts *conflictFacts
		want  reconcileRow
	}{
		"not read":       {nil, rowError},
		"read faulted":   {&conflictFacts{fault: true, depth: 6, tx: other}, rowError},
		"no transaction": {&conflictFacts{depth: 6}, rowError},
		"malleated twin": {&conflictFacts{depth: 6, tx: twinOf(t, tx)}, rowMalleated},
		"other spender":  {&conflictFacts{depth: 6, tx: other}, rowConflict},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ev := &reconcileEvidence{conflicts: map[string]conflictFacts{}}
			if tc.facts != nil {
				ev.conflicts["x"] = *tc.facts
			}
			got := (&reconcileCycle{ev: ev}).twinCheck(it, decision)
			if got.row != tc.want {
				t.Fatalf("row %v, want %v", got.row, tc.want)
			}
			if tc.want != rowError && (got.competing != "x" || got.depth != 6) {
				t.Fatalf("conflict lost: %+v", got)
			}
		})
	}
}
