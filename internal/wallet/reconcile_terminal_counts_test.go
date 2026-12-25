package wallet

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
)

// This file compiles on the release before terminal marks: its expected
// figures were recorded by running it there, so they are that release's.

// baseFigures flattens a snapshot to its non-zero fields as the release
// before terminal marks published them, sorted: the fields that release did
// not have and the cycle's time are left out, and so is any field named in
// skip (a prefix ending in "." skips a group).
func baseFigures(t *testing.T, snap ReconcileSnapshot, skip ...string) string {
	t.Helper()
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	skip = append(skip, "last_cycle_at", "outstanding", "backfill_outstanding", "backfill_terminal")
	var out []string
	var walk func(prefix string, m map[string]any)
	walk = func(prefix string, m map[string]any) {
		for name, value := range m {
			key := prefix + name
			if slices.Contains(skip, key) || strings.HasPrefix(name, "backfill_terminal_") ||
				slices.ContainsFunc(skip, func(s string) bool { return strings.HasSuffix(s, ".") && strings.HasPrefix(key, s) }) {
				continue
			}
			switch v := value.(type) {
			case map[string]any:
				walk(key+".", v)
			case bool:
				if v {
					out = append(out, key+"=true")
				}
			case float64:
				if v != 0 {
					out = append(out, fmt.Sprintf("%s=%v", key, v))
				}
			default:
				out = append(out, fmt.Sprintf("%s=%v", key, v))
			}
		}
	}
	walk("", fields)
	slices.Sort(out)
	return strings.Join(out, " ")
}

// clearSpentBy leaves output id unspent by any wallet child.
func (h *reconcileHarness) clearSpentBy(id uint) {
	h.store.mu.Lock()
	defer h.store.mu.Unlock()
	for _, outputs := range h.store.outs.byTx {
		for _, output := range outputs {
			if output.ID == id {
				output.SpentBy = nil
			}
		}
	}
}

// outputOf is the id of txid's first output.
func (h *reconcileHarness) outputOf(txid string) uint {
	h.store.mu.Lock()
	defer h.store.mu.Unlock()
	outputs := h.store.outs.byTx[h.rowIDLocked(txid)]
	if len(outputs) == 0 {
		h.t.Fatalf("%s has no output", txid)
	}
	return outputs[0].ID
}

func (h *reconcileHarness) rowIDLocked(txid string) uint {
	for _, row := range h.store.rows {
		if row.TxID != nil && *row.TxID == txid {
			return row.ID
		}
	}
	h.t.Fatalf("no row %s", txid)
	return 0
}

// storeOwnProof puts a proof of the wallet transaction txid in the local
// proof store, as when the node learns it was mined.
func (h *reconcileHarness) storeOwnProof(txid string) {
	h.t.Helper()
	h.store.mu.Lock()
	raw := h.store.known[txid].RawTx
	h.store.mu.Unlock()
	tx, err := transaction.NewTransactionFromBytes(raw)
	if err != nil {
		h.t.Fatal(err)
	}
	beef, _ := mineAt(h.t, h.svc, tx)
	storeStatusBEEF(h.t, h.svc, beef)
}

// TestReconcileSkippedRowsCountAsBefore is fix 1 item 2: on the same wallet
// state, every field the release before terminal marks published (each
// count of the cycle and the totals, the backlogs, settled, stuck and
// unsettled figures, passes and cycles) reads what that release read, pass
// after pass: before and after the marks exist, with the holds running and
// run out, after a member gets its own proof while the hold its last skip
// renewed still runs (still failed_unproven), after a member's outputs are
// no longer spent by a child (passed by as nothing to release), once that
// proof is read (failed_live), and after a restart. The chains fit in one batch, so each pass is
// one cycle in both releases.
func TestReconcileSkippedRowsCountAsBefore(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	store := h.counting()
	_, members, _ := h.deadChains(4, 10, 4600)
	start := time.Now()
	type phase struct {
		name  string
		hours int
		setup func()
		want  string
	}
	phases := []phase{
		{"first pass", 0, nil, wantFirstPass},
		{"holds running", 0, nil, wantHoldsRunning},
		{"holds run out", 3, nil, wantHoldsOut},
		{"own proof under a renewed hold", 3, func() { h.storeOwnProof(members[5]) }, wantProofHeld},
		{"outputs no longer spent", 6, func() { h.clearSpentBy(h.outputOf(members[2])) }, wantNothingToRelease},
		{"own proof", 9, nil, wantOwnProof},
		{"restart", 12, func() {
			h.reopen(ReconcileConfig{})
			store = h.counting()
			h.r.markRestartRecheck(context.Background(), true)
		}, wantRestart},
	}
	for _, p := range phases {
		if p.setup != nil {
			p.setup()
		}
		h.fillPassCost(store, start, p.hours)
		if got := baseFigures(t, h.r.Snapshot()); got != p.want {
			t.Errorf("%s:\n got  %s\n want %s", p.name, got, p.want)
		}
	}
}

// TestReconcileSkippedRowsCountAsBeforeOverPages is item 2 on chains longer
// than a batch: later passes take fewer cycles than before, so the per-cycle
// figures and the cycle and pass counters move sooner, but every total
// summed over each pass, and every backlog, settled, stuck and unsettled
// figure at its end, reads what the release before read.
func TestReconcileSkippedRowsCountAsBeforeOverPages(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	store := h.counting()
	h.deadChains(3, 50, 4650)
	start := time.Now()
	for i, want := range []string{wantPagesFirst, wantPagesHeld, wantPagesOut} {
		h.fillPassCost(store, start, []int{0, 0, 3}[i])
		if got := baseFigures(t, h.r.Snapshot(), "cycles", "passes_completed", "cycle."); got != want {
			t.Errorf("pass %d:\n got  %s\n want %s", i+1, got, want)
		}
	}
}

// Recorded on the release before terminal marks (2e17a911).
const (
	wantFirstPass        = "backfill_passes=1 cycle.backfill_examined=40 cycle.failed_unproven=40 cycle.lookups=8 cycles=1 enabled=true passes_completed=1 settled=true totals.backfill_examined=40 totals.failed_unproven=40 totals.lookups=8"
	wantHoldsRunning     = "backfill_passes=2 cycle.backfill_examined=40 cycle.failed_unproven=40 cycles=2 enabled=true passes_completed=2 settled=true totals.backfill_examined=80 totals.failed_unproven=80 totals.lookups=8"
	wantHoldsOut         = "backfill_passes=3 cycle.backfill_examined=40 cycle.failed_unproven=40 cycle.lookups=8 cycles=3 enabled=true passes_completed=3 settled=true totals.backfill_examined=120 totals.failed_unproven=120 totals.lookups=16"
	wantProofHeld        = "backfill_passes=4 cycle.backfill_examined=40 cycle.failed_unproven=40 cycles=4 enabled=true passes_completed=4 settled=true totals.backfill_examined=160 totals.failed_unproven=160 totals.lookups=16"
	wantNothingToRelease = "backfill_passes=5 cycle.backfill_examined=40 cycle.failed_live=1 cycle.failed_unproven=38 cycle.lookups=8 cycles=5 enabled=true passes_completed=5 settled=true totals.backfill_examined=200 totals.failed_live=1 totals.failed_unproven=198 totals.lookups=24"
	wantOwnProof         = "backfill_passes=6 cycle.backfill_examined=40 cycle.failed_live=1 cycle.failed_unproven=38 cycle.lookups=8 cycles=6 enabled=true passes_completed=6 settled=true totals.backfill_examined=240 totals.failed_live=2 totals.failed_unproven=236 totals.lookups=32"
	wantRestart          = "backfill_passes=1 cycle.backfill_examined=40 cycle.failed_live=1 cycle.failed_unproven=38 cycle.lookups=8 cycles=1 enabled=true passes_completed=1 settled=true totals.backfill_examined=40 totals.failed_live=1 totals.failed_unproven=38 totals.lookups=8"
	wantPagesFirst       = "backfill_passes=1 enabled=true settled=true totals.backfill_examined=150 totals.failed_unproven=150 totals.lookups=6"
	wantPagesHeld        = "backfill_passes=2 enabled=true settled=true totals.backfill_examined=300 totals.failed_unproven=300 totals.lookups=6"
	wantPagesOut         = "backfill_passes=3 enabled=true settled=true totals.backfill_examined=450 totals.failed_unproven=450 totals.lookups=12"
)
