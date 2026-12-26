package wallet

import (
	"context"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// repairHarness is a harness whose reconciler relies on a settled marker, so
// a new wallet transaction clears Settled before any cycle runs, as the
// create hook does on a node (invalidatePersistedGeneration).
func repairHarness(t *testing.T, cfg ReconcileConfig) *reconcileHarness {
	t.Helper()
	h := newReconcileHarness(t, cfg)
	h.r.persistence = &reconcilePersistence{
		path: t.TempDir() + "/settled.json", policy: "test-policy", loaded: true,
		source: generationSourceFunc(func(context.Context) (reconcileGeneration, error) {
			return reconcileGeneration{}, nil
		}),
	}
	return h
}

// invalidateSettled is the create hook's invalidation of a settled wallet.
func (h *reconcileHarness) invalidateSettled() {
	h.r.persistence.loaded = true
	h.r.invalidatePersistedGeneration()
}

// newWalletTx is a wallet transaction made now: the hook's invalidation,
// then a pending row (young under a MinAge of an hour).
func (h *reconcileHarness) newWalletTx() {
	h.t.Helper()
	h.invalidateSettled()
	tx := h.spendTx(randomOutpoint(900 + int(h.sats)))
	txid := tx.TxID().String()
	h.store.add(&entity.Transaction{Status: wdk.TxStatusUnproven, TxID: &txid, CreatedAt: time.Now()},
		&entity.KnownTx{TxID: txid, Status: wdk.ProvenTxStatusUnmined, RawTx: tx.Bytes()})
}

// outageRow is a pending row no pass can settle: every source faults for it.
func (h *reconcileHarness) outageRow(i int) string {
	coin := randomOutpoint(950 + i)
	h.spends.unspent(coin.key())
	txid := h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
	h.ev.set(txid, sourceFault(spv.BEEFSourceARC, "unavailable"), sourceFault(spv.BEEFSourceWoC, "unavailable"))
	return txid
}

// TestRepairPassesFieldSequence is the field sequence: a node up for long
// (many passes done), settled, receives one wallet transaction. The repair is
// active until the next cycle, with nothing left to examine, and never counts
// the node's earlier passes: RepairPasses stays 0, then the repair line is
// gone.
func TestRepairPassesFieldSequence(t *testing.T) {
	h := repairHarness(t, ReconcileConfig{MinAge: time.Hour})
	for i := 0; i < 8; i++ {
		h.cycle()
	}
	long := h.r.Snapshot()
	if !long.Settled || long.RepairActive() || long.PassesCompleted < 8 || long.RepairPasses != 0 {
		t.Fatalf("a long-running settled node: %+v", long)
	}
	h.newWalletTx()
	window := h.r.Snapshot()
	if window.Settled || !window.RepairActive() || window.Backlog != 0 || window.RepairPasses != 0 || window.PassesCompleted != long.PassesCompleted {
		t.Fatalf("the window after a new wallet transaction: %+v", window)
	}
	h.cycle()
	done := h.r.Snapshot()
	if !done.Settled || done.RepairActive() || done.RepairPasses != 0 || done.Backlog != 0 || done.Cycle.Young != 1 {
		t.Fatalf("after the young row's cycle: %+v", done)
	}
	if done.PassesCompleted <= long.PassesCompleted {
		t.Fatalf("passes_completed must keep counting every pass: %d then %d", long.PassesCompleted, done.PassesCompleted)
	}
}

// TestRepairPassesCountsARealBacklog: a repair with rows no pass settles
// counts its passes from the first one, and its backlog stays.
func TestRepairPassesCountsARealBacklog(t *testing.T) {
	h := repairHarness(t, ReconcileConfig{})
	for i := 0; i < 5; i++ {
		h.cycle() // a settled history before the repair
	}
	before := h.r.Snapshot().PassesCompleted
	h.invalidateSettled()
	h.outageRow(1)
	for pass := uint64(1); pass <= 4; pass++ {
		h.cycle()
		snap := h.r.Snapshot()
		if snap.Settled || !snap.RepairActive() || snap.Backlog == 0 || snap.LastPassUnsettled != 1 {
			t.Fatalf("pass %d reads as done: %+v", pass, snap)
		}
		if snap.RepairPasses != pass || snap.PassesCompleted != before+pass {
			t.Fatalf("pass %d: repair_passes %d, passes_completed %d (was %d)", pass, snap.RepairPasses, snap.PassesCompleted, before)
		}
	}
}

// TestRepairPassesResetsWhenSettledAndStartsAgain: the count resets when the
// wallet settles and starts again at the next activation.
func TestRepairPassesResetsWhenSettledAndStartsAgain(t *testing.T) {
	h := repairHarness(t, ReconcileConfig{})
	h.cycle()
	h.invalidateSettled()
	txid := h.outageRow(2)
	for i := 0; i < 3; i++ {
		h.cycle()
	}
	if snap := h.r.Snapshot(); snap.RepairPasses != 3 || !snap.RepairActive() {
		t.Fatalf("three passes into the repair: %+v", snap)
	}
	// The row completes: the next pass settles the wallet.
	h.store.mu.Lock()
	for _, row := range h.store.rows {
		if row.TxID != nil && *row.TxID == txid {
			row.Status = wdk.TxStatusCompleted
		}
	}
	h.store.scope = nil
	h.store.mu.Unlock()
	h.cycle()
	settled := h.r.Snapshot()
	if !settled.Settled || settled.RepairActive() || settled.RepairPasses != 0 {
		t.Fatalf("settled: %+v", settled)
	}
	h.cycle()
	h.invalidateSettled()
	h.outageRow(3)
	h.cycle()
	if snap := h.r.Snapshot(); snap.RepairPasses != 1 || snap.PassesCompleted < 6 {
		t.Fatalf("the next activation must start at 1, not carry the earlier repair or the uptime: %+v", snap)
	}
	h.cycle()
	if snap := h.r.Snapshot(); snap.RepairPasses != 2 {
		t.Fatalf("second pass of the next repair: %+v", snap)
	}
}

// TestRepairPassesAfterRestoreStartsAtZero: a settled marker restored at boot
// carries the old process's pass count, which is not this repair's.
func TestRepairPassesAfterRestoreStartsAtZero(t *testing.T) {
	h := repairHarness(t, ReconcileConfig{})
	state := &reconcileSettledState{Snapshot: ReconcileSnapshot{Enabled: true, Settled: true, PassesCompleted: 3463}}
	h.r.mu.Lock()
	h.r.restoreSettledLocked(h.r.persistence, state, reconcileGeneration{})
	h.r.mu.Unlock()
	h.invalidateSettled()
	h.outageRow(4)
	h.cycle()
	if snap := h.r.Snapshot(); snap.RepairPasses != 1 || snap.PassesCompleted != 3464 {
		t.Fatalf("restored count leaked into the repair: %+v", snap)
	}
}
