package wallet

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
)

// The dead-chain fixture is shaped like the field wallet (D3 (c)): long
// chains of failed transactions the toolbox failed by itself, with no dead
// record. Each chain's root spends an external coin verified unspent that
// nobody sees (row 9); every other member spends its parent's only output.
// The last member keeps a listed, fundable change output. The field wallet
// had about 86,000 such rows; deadChainCount x deadChainLength keeps this one
// at 1,000 so the passes run in well under a second.
const (
	deadChainCount  = 20
	deadChainLength = 50
)

// countingStore counts the backfill's per-row work on the fake store: the
// stored transactions read (KnownTxs ids) and the output pages read.
type countingStore struct {
	*fakeReconcileStore
	mu          sync.Mutex
	knownIDs    int
	outputPages int
}

func (s *countingStore) KnownTxs(ctx context.Context, txids []string) (map[string]*entity.KnownTx, error) {
	s.mu.Lock()
	s.knownIDs += len(txids)
	s.mu.Unlock()
	return s.fakeReconcileStore.KnownTxs(ctx, txids)
}

func (s *countingStore) TxOutputs(ctx context.Context, txRowID uint, offset, limit int) ([]*entity.Output, error) {
	s.mu.Lock()
	s.outputPages++
	s.mu.Unlock()
	return s.fakeReconcileStore.TxOutputs(ctx, txRowID, offset, limit)
}

// take returns the counts since the last take and resets them.
func (s *countingStore) take() (known, outputs int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	known, outputs = s.knownIDs, s.outputPages
	s.knownIDs, s.outputPages = 0, 0
	return known, outputs
}

// counting puts a countingStore under the reconciler.
func (h *reconcileHarness) counting() *countingStore {
	store := &countingStore{fakeReconcileStore: h.store}
	h.r.store = store
	return store
}

// deadChains adds n chains of length failed transactions (see above) and
// returns the roots, the other members, and each chain's change output id.
func (h *reconcileHarness) deadChains(n, length, seed int) (roots, members []string, change []uint) {
	h.t.Helper()
	for c := 0; c < n; c++ {
		coin := randomOutpoint(seed + c)
		h.spends.unspent(coin.key())
		prev := h.addFailed(h.spendTx(coin))
		roots = append(roots, prev)
		out := h.addOutput(prev, 0, "", false)
		for i := 1; i < length; i++ {
			txid := h.addFailed(h.spendTx(outpoint{txid: prev}))
			h.spentBy(out, h.rowID(txid))
			members = append(members, txid)
			if i == length-1 {
				change = append(change, h.addOutput(txid, 0, "default", true))
			} else {
				out = h.addOutput(txid, 0, "", false)
			}
			prev = txid
		}
	}
	return roots, members, change
}

// passCost is one backfill pass's cost: the stored transactions it read,
// its upstream lookups and its cycles.
type passCost struct{ known, lookups, cycles int }

// fillPass runs cycles until the backfill's pass ends, at hours past start
// (so every in-memory hold of the pass before has run out, as on a wallet
// whose pass takes longer than a hold), and returns the stored transactions
// the pass read and its lookups.
func (h *reconcileHarness) fillPass(store *countingStore, start time.Time, hours int) (known, lookups int) {
	h.t.Helper()
	cost := h.fillPassCost(store, start, hours)
	return cost.known, cost.lookups
}

// fillPassCost is fillPass with the pass's cycles.
func (h *reconcileHarness) fillPassCost(store *countingStore, start time.Time, hours int) passCost {
	h.t.Helper()
	h.clockAll(start, hours)
	store.take()
	var cost passCost
	for i := 0; i < 10_000; i++ {
		out := h.cycle()
		cost.lookups += out.counts.Lookups
		cost.cycles++
		if out.fill != nil && out.fill.ended {
			cost.known, _ = store.take()
			return cost
		}
	}
	h.t.Fatal("the backfill pass never ended")
	return cost
}

// TestReconcileDeadChainsAreNotReExaminedEveryPass is item 1 (a): a failed
// transaction repair can never resolve on local state (waiting on a failed
// parent with no record) is examined once; later passes only re-read its
// evidence, take no batch slot for it and ask nothing upstream for it, so
// a pass takes a fraction of the cycles. The roots, which need upstream
// evidence, are examined every pass. The repair outcome is the same either
// way: nothing is failed, recorded or released, and the wallet settles.
func TestReconcileDeadChainsAreNotReExaminedEveryPass(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	store := h.counting()
	roots, members, change := h.deadChains(deadChainCount, deadChainLength, 4000)
	total := len(roots) + len(members)
	start := time.Now()
	first := h.fillPassCost(store, start, 0)
	if first.known < total || first.cycles < total/100 {
		t.Fatalf("the first pass read %d stored transactions in %d cycles, want all %d in at least %d",
			first.known, first.cycles, total, total/100)
	}
	for pass := 1; pass <= 3; pass++ {
		cost := h.fillPassCost(store, start, 3*pass)
		if 3*cost.cycles > first.cycles {
			t.Fatalf("pass %d took %d cycles, want at most a third of the first pass's %d", pass, cost.cycles, first.cycles)
		}
		if cost.lookups > 4*len(roots) {
			t.Fatalf("pass %d used %d lookups, want at most the roots' %d", pass, cost.lookups, 4*len(roots))
		}
		if snap := h.r.Snapshot(); !snap.Settled {
			t.Fatalf("pass %d: the wallet is not settled: %+v", pass, snap)
		}
	}
	if len(h.kvWithPrefix(reconcileDeadPrefix)) != 0 || h.relinquishCalls() != 0 || len(h.store.events) != 0 {
		t.Fatal("repair changed a transaction or an output of a chain it cannot resolve")
	}
	for _, id := range change {
		if !h.listed(id) {
			t.Fatal("a chain's change left the funding index")
		}
	}
}

// TestReconcileRestartDoesNotReExamineDeadChains is item 1 (b): a restart in
// the middle of a pass resumes it and runs one more full pass before the
// wallet settles, and neither pass examines a transaction examined before
// the restart again, except the roots: each takes a fraction of the first
// pass's cycles.
func TestReconcileRestartDoesNotReExamineDeadChains(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	store := h.counting()
	roots, _, _ := h.deadChains(deadChainCount, deadChainLength, 4100)
	start := time.Now()
	first := h.fillPassCost(store, start, 0)
	h.clockAll(start, 3)
	h.r.cfg.Batch = 5
	h.cycle() // part of a second pass, five rows wide
	h.reopen(ReconcileConfig{})
	store = h.counting()
	resumed := h.fillPassCost(store, start, 6)
	if 3*resumed.cycles > first.cycles || resumed.lookups > 4*len(roots) {
		t.Fatalf("the resumed pass took %d cycles and %d lookups, want at most a third of the first pass's %d cycles and the roots' %d lookups",
			resumed.cycles, resumed.lookups, first.cycles, 4*len(roots))
	}
	if h.r.Snapshot().Settled {
		t.Fatal("a resumed pass settled the wallet")
	}
	full := h.fillPassCost(store, start, 9)
	if 3*full.cycles > first.cycles || full.lookups > 4*len(roots) {
		t.Fatalf("the full pass after the restart took %d cycles and %d lookups, want at most a third of the first pass's %d cycles and the roots' %d lookups",
			full.cycles, full.lookups, first.cycles, 4*len(roots))
	}
	if snap := h.r.Snapshot(); !snap.Settled {
		t.Fatalf("the full pass after the restart did not settle the wallet: %+v", snap)
	}
}
