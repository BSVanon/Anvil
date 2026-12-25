package wallet

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// fakeWalletState is everything of the fake wallet but its key-value table:
// statuses and labels, known rows, outputs and the fundable index.
type fakeWalletState struct {
	Rows    map[uint][2]any
	Known   map[string][2]any
	Outputs map[uint][3]any
	UTXOs   map[uint]any
	Events  int
}

func (h *reconcileHarness) walletState() fakeWalletState {
	s := h.store
	s.mu.Lock()
	defer s.mu.Unlock()
	state := fakeWalletState{Rows: map[uint][2]any{}, Known: map[string][2]any{}, Outputs: map[uint][3]any{},
		UTXOs: map[uint]any{}, Events: len(s.events)}
	for _, row := range s.rows {
		state.Rows[row.ID] = [2]any{row.Status, strings.Join(row.Labels, ",")}
	}
	for txid, known := range s.known {
		state.Known[txid] = [2]any{known.Status, len(known.MerklePath)}
	}
	for _, outputs := range s.outs.byTx {
		for _, output := range outputs {
			basket, spentBy := "", uint(0)
			if output.BasketName != nil {
				basket = *output.BasketName
			}
			if output.SpentBy != nil {
				spentBy = *output.SpentBy
			}
			state.Outputs[output.ID] = [3]any{basket, output.Spendable, spentBy}
		}
	}
	for id, utxo := range s.outs.utxos {
		reserved := uint(0)
		if utxo.ReservedByID != nil {
			reserved = *utxo.ReservedByID
		}
		state.UTXOs[id] = [2]any{utxo.Satoshis, reserved}
	}
	return state
}

func (h *reconcileHarness) terminalMarkOf(txid string) *terminalMark {
	h.t.Helper()
	mark, err := readTerminalMark(context.Background(), h.store, txid)
	if err != nil {
		h.t.Fatal(err)
	}
	return mark
}

// TestReconcileTerminalMarkChangesNothingButHowOftenRepairLooks is item 2:
// the first pass marks every chain member waiting on a failed parent, and
// no root; the marks are durable values naming the parent, written once
// (a later pass that skips them writes none, and writing one again writes
// the same bytes); statuses, labels, outputs, the fundable index and the
// toolbox events are the same before and after marking.
func TestReconcileTerminalMarkChangesNothingButHowOftenRepairLooks(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	store := h.counting()
	roots, members, _ := h.deadChains(4, 10, 4200)
	before := h.walletState()
	start := time.Now()
	h.fillPass(store, start, 0)
	if got := h.r.Snapshot().Totals.BackfillTerminalMarked; got != len(members) {
		t.Fatalf("%d marked, want the %d members", got, len(members))
	}
	for _, root := range roots {
		if h.terminalMarkOf(root) != nil {
			t.Fatal("a root, which needs upstream evidence, was marked terminal")
		}
	}
	marks := h.kvWithPrefix(reconcileTerminalPrefix)
	for _, txid := range members {
		mark := h.terminalMarkOf(txid)
		if mark == nil || len(mark.Parents) != 1 {
			t.Fatalf("member %s: mark %+v", txid, mark)
		}
	}
	if after := h.walletState(); !reflect.DeepEqual(before, after) {
		t.Fatalf("marking changed the wallet:\nbefore %+v\nafter  %+v", before, after)
	}
	h.fillPass(store, start, 3)
	snap := h.r.Snapshot()
	if snap.Cycle.BackfillTerminalMarked != 0 || snap.Totals.BackfillTerminalMarked != len(members) ||
		snap.Totals.BackfillTerminalSkipped != len(members) {
		t.Fatalf("the second pass did not skip the marks: %+v", snap.Totals)
	}
	if again := h.kvWithPrefix(reconcileTerminalPrefix); !reflect.DeepEqual(marks, again) {
		t.Fatal("skipping a mark rewrote it")
	}
	var mark terminalMark
	if err := json.Unmarshal([]byte(marks[reconcileTerminalPrefix+members[0]]), &mark); err != nil {
		t.Fatal(err)
	}
	if err := writeTerminalMark(context.Background(), h.store, members[0], mark); err != nil {
		t.Fatal(err)
	}
	if again := h.kvWithPrefix(reconcileTerminalPrefix); !reflect.DeepEqual(marks, again) {
		t.Fatal("writing a mark again changed its bytes")
	}
	if after := h.walletState(); !reflect.DeepEqual(before, after) {
		t.Fatalf("skipping marks changed the wallet:\nbefore %+v\nafter  %+v", before, after)
	}
}

// TestReconcileTerminalMarkDropsOnNewEvidence is item 3: a mark stops
// holding once a parent gets a dead record, from a root proven dead in the
// same backfill page or an earlier one, or once a parent leaves the failed
// status. The mark is dropped and the row is examined again: proven dead by
// ancestry, it gets its record and its listed change is released.
func TestReconcileTerminalMarkDropsOnNewEvidence(t *testing.T) {
	for _, tc := range []struct {
		name  string
		batch int
	}{{"same page", 0}, {"later page", 1}} {
		t.Run(tc.name, func(t *testing.T) {
			h := newReconcileHarness(t, ReconcileConfig{Batch: tc.batch})
			store := h.counting()
			roots, members, change := h.deadChains(1, 3, 4300)
			start := time.Now()
			h.fillPass(store, start, 0)
			for _, txid := range members {
				if h.terminalMarkOf(txid) == nil {
					t.Fatalf("%s not marked", txid)
				}
			}
			// The root's coin is now spent by a mined conflict, six deep.
			coin := randomOutpoint(4300)
			h.spends.spentBy(coin.key(), h.mineConflict(6), true)
			h.fillPass(store, start, 3)
			for _, txid := range append(roots, members...) {
				if _, ok := h.kvWithPrefix(reconcileDeadPrefix)[reconcileDeadPrefix+txid]; !ok {
					t.Fatalf("%s has no dead record after its root was proven dead", txid)
				}
			}
			for _, txid := range members {
				if h.terminalMarkOf(txid) != nil {
					t.Fatalf("%s is still marked terminal", txid)
				}
			}
			if h.listed(change[0]) {
				t.Fatal("the chain's change is still listed although the chain is proven dead")
			}
			if got := h.r.Snapshot().Totals.BackfillTerminalDropped; got != len(members) {
				t.Fatalf("%d marks dropped, want %d", got, len(members))
			}
		})
	}
	t.Run("parent completed", func(t *testing.T) {
		h := newReconcileHarness(t, ReconcileConfig{})
		store := h.counting()
		roots, members, _ := h.deadChains(1, 3, 4400)
		start := time.Now()
		h.fillPass(store, start, 0)
		h.store.mu.Lock()
		for _, row := range h.store.rows {
			if *row.TxID == roots[0] {
				row.Status = wdk.TxStatusCompleted
			}
		}
		h.store.scope = nil
		h.store.mu.Unlock()
		h.fillPass(store, start, 3)
		if h.terminalMarkOf(members[0]) != nil || h.terminalMarkOf(members[1]) == nil {
			t.Fatal("want the completed root's child unmarked and the grandchild still marked")
		}
		if got := h.r.Snapshot().Totals.BackfillTerminalDropped; got != 1 {
			t.Fatalf("%d marks dropped, want 1", got)
		}
	})
}

// TestReconcileRestartSeedsTheRealBacklog is items 1 (c), 4 and 5: after a
// restart the backlog is seeded with every failed row (BackfillBacklog keeps
// its meaning), and the new fields tell the real work: the terminal rows of
// the last full pass, and the rest still to examine. Once settled both
// backlogs are 0 and the terminal count stays.
func TestReconcileRestartSeedsTheRealBacklog(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	store := h.counting()
	roots, members, _ := h.deadChains(deadChainCount, deadChainLength, 4500)
	total := int64(len(roots) + len(members))
	start := time.Now()
	h.fillPass(store, start, 0)
	if snap := h.r.Snapshot(); !snap.Settled || snap.BackfillTerminal != int64(len(members)) || snap.Outstanding != 0 {
		t.Fatalf("after the first pass: %+v", snap)
	}
	h.reopen(ReconcileConfig{Batch: 5}) // a narrow batch, so the resumed pass spans cycles
	store = h.counting()
	h.r.markRestartRecheck(context.Background(), true)
	snap := h.r.Snapshot()
	if snap.BackfillBacklog != total || snap.Backlog != total {
		t.Fatalf("restart seed %d/%d, want every failed row %d", snap.BackfillBacklog, snap.Backlog, total)
	}
	if snap.BackfillTerminal != int64(len(members)) || snap.BackfillOutstanding != int64(len(roots)) ||
		snap.Outstanding != int64(len(roots)) {
		t.Fatalf("restart seed terminal %d outstanding %d/%d, want %d and %d", snap.BackfillTerminal,
			snap.BackfillOutstanding, snap.Outstanding, len(members), len(roots))
	}
	h.clockAll(start, 3)
	h.cycle()
	if snap := h.r.Snapshot(); snap.Outstanding > int64(len(roots)) || snap.Backlog <= snap.Outstanding {
		t.Fatalf("mid-pass after the restart: backlog %d outstanding %d", snap.Backlog, snap.Outstanding)
	}
	h.fillPass(store, start, 3)
	h.fillPass(store, start, 6)
	if snap := h.r.Snapshot(); !snap.Settled || snap.Outstanding != 0 || snap.BackfillTerminal != int64(len(members)) {
		t.Fatalf("settled after the restart: %+v", snap)
	}
}

// TestReconcileFieldShapedWalletSettlesInBoundedPasses is item 6: a wallet
// shaped like the field node's (many failed transactions in dead chains,
// change listed at each chain's end; sizes set here) settles on its first
// full pass, and every pass after costs a fraction of its cycles and only
// the lookups of the rows that need upstream evidence: the chains' roots.
func TestReconcileFieldShapedWalletSettlesInBoundedPasses(t *testing.T) {
	const chains, length = 60, 50 // 3,000 failed rows
	h := newReconcileHarness(t, ReconcileConfig{})
	store := h.counting()
	roots, members, _ := h.deadChains(chains, length, 5000)
	start := time.Now()
	first := h.fillPassCost(store, start, 0)
	if snap := h.r.Snapshot(); !snap.Settled || snap.Outstanding != 0 || snap.BackfillTerminal != int64(len(members)) {
		t.Fatalf("the first full pass did not settle: %+v", snap)
	}
	for pass := 1; pass <= 3; pass++ {
		before := h.r.Snapshot().Totals
		cost := h.fillPassCost(store, start, 3*pass)
		after := h.r.Snapshot()
		if cost.lookups > 4*len(roots) || 3*cost.cycles > first.cycles {
			t.Fatalf("pass %d took %d cycles and %d lookups (first pass %d, %d), want at most a third of the cycles and the roots' %d lookups",
				pass, cost.cycles, cost.lookups, first.cycles, first.lookups, 4*len(roots))
		}
		if skipped := after.Totals.BackfillTerminalSkipped - before.BackfillTerminalSkipped; skipped != len(members) {
			t.Fatalf("pass %d skipped %d terminal rows, want %d", pass, skipped, len(members))
		}
		if !after.Settled || after.Outstanding != 0 {
			t.Fatalf("pass %d: %+v", pass, after)
		}
	}
}

// deadChainReadsPerSkip bounds the reads one skipped chain member takes
// (reconcileTerminalSkipReads): its mark, its own record, its parent's
// record, the proof store, its outputs and their fundable rows, and its
// share of the page's chunked reads.
const deadChainReadsPerSkip = 7

// TestReconcileSettledPassIsCheapInCycles is fix 1 item 3: on a settled
// wallet a skipped terminal row takes no slot of the batch, so one pass takes
// at most ceil(unmarked/batch) + ceil(marked/skip cap) cycles, where the
// skip cap is the rows the cycle's terminal reads allow; and it asks nothing
// upstream for a marked row: with the roots' holds running the pass asks
// nothing at all, and with them run out only the roots are asked about.
func TestReconcileSettledPassIsCheapInCycles(t *testing.T) {
	const chains, length = 60, 50 // 3,000 failed rows
	h := newReconcileHarness(t, ReconcileConfig{})
	store := h.counting()
	roots, members, _ := h.deadChains(chains, length, 5100)
	start := time.Now()
	h.fillPassCost(store, start, 0)
	ceil := func(a, b int) int { return (a + b - 1) / b }
	skipCap := reconcileTerminalSkipReads / deadChainReadsPerSkip
	bound := ceil(len(roots), h.r.cfg.Batch) + ceil(len(members), skipCap)
	probes := func() int {
		h.ev.mu.Lock()
		defer h.ev.mu.Unlock()
		return h.ev.probes
	}
	before := probes()
	cost := h.fillPassCost(store, start, 0) // every hold of the first pass still running
	if cost.cycles > bound || cost.lookups != 0 || probes() != before {
		t.Fatalf("a settled pass took %d cycles and %d lookups (%d probes), want at most %d cycles and none",
			cost.cycles, cost.lookups, probes()-before, bound)
	}
	t.Logf("settled pass: %d cycles for %d unmarked and %d marked rows (bound %d)", cost.cycles, len(roots), len(members), bound)
	if snap := h.r.Snapshot(); !snap.Settled || snap.Cycle.BackfillTerminalSkipped == 0 {
		t.Fatalf("the settled pass: %+v", snap)
	}
	// Each skip takes at least four reads (its mark, its own record, the
	// proof store, its outputs), so no cycle skips more than a quarter of
	// the cap's reads.
	for i := 0; ; i++ {
		out := h.cycle()
		if skipped := out.counts.BackfillTerminalSkipped; skipped > reconcileTerminalSkipReads/4 {
			t.Fatalf("one cycle skipped %d terminal rows, more than its reads allow (%d)", skipped, reconcileTerminalSkipReads/4)
		}
		if out.fill != nil && out.fill.ended {
			break
		}
		if i > 100 {
			t.Fatal("the pass never ended")
		}
	}
	cost = h.fillPassCost(store, start, 3) // the roots' holds run out
	if cost.lookups == 0 || cost.lookups > 4*len(roots) {
		t.Fatalf("with the holds run out the pass used %d lookups, want some and at most the roots' %d", cost.lookups, 4*len(roots))
	}
}

// TestReconcileTerminalMarkDropsOnItsOwnProof is fix 1 item 1: a marked T
// that gets a proof of its own (in the local proof store, or a merkle path
// or completed status on its known row) loses its mark, and repair examines
// it again: once its unproven hold has run out (fillRow reads the hold
// before the proof, as it always did) it is failed but mined, counted
// failed_live and left alone. Its child, whose evidence did not change,
// stays marked.
func TestReconcileTerminalMarkDropsOnItsOwnProof(t *testing.T) {
	for _, tc := range []struct {
		name  string
		proof func(h *reconcileHarness, txid string)
	}{
		{"proof store", func(h *reconcileHarness, txid string) { h.storeOwnProof(txid) }},
		{"known path", func(h *reconcileHarness, txid string) {
			h.store.mu.Lock()
			h.store.known[txid].MerklePath = []byte{1}
			h.store.mu.Unlock()
		}},
		{"known completed", func(h *reconcileHarness, txid string) {
			h.store.mu.Lock()
			h.store.known[txid].Status = wdk.ProvenTxStatusCompleted
			h.store.mu.Unlock()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newReconcileHarness(t, ReconcileConfig{})
			store := h.counting()
			_, members, _ := h.deadChains(1, 4, 4700)
			start := time.Now()
			h.fillPass(store, start, 0)
			if h.terminalMarkOf(members[0]) == nil || h.terminalMarkOf(members[1]) == nil {
				t.Fatal("the members were not marked")
			}
			tc.proof(h, members[0])
			before := h.r.Snapshot().Totals
			h.fillPass(store, start, 3) // its unproven hold run out, as fillRow checks the hold first
			after := h.r.Snapshot().Totals
			if h.terminalMarkOf(members[0]) != nil || h.terminalMarkOf(members[1]) == nil {
				t.Fatal("want the proven member unmarked and its child still marked")
			}
			if after.FailedLive-before.FailedLive != 1 || after.BackfillTerminalDropped-before.BackfillTerminalDropped != 1 {
				t.Fatalf("failed_live %d, dropped %d, want 1 and 1", after.FailedLive-before.FailedLive,
					after.BackfillTerminalDropped-before.BackfillTerminalDropped)
			}
		})
	}
}
