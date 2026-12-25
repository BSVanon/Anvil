package wallet

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// releaseHookStore is the reconciler's store with hooks in the release loop:
// at a fundable-index read, and right after a relinquish call returns.
type releaseHookStore struct {
	reconcileStore
	onUTXOs func(ids []uint)
	after   func(txid string)
}

func (s *releaseHookStore) UserUTXOs(ctx context.Context, ids []uint) (map[uint]*entity.UserUTXO, error) {
	rows, err := s.reconcileStore.UserUTXOs(ctx, ids)
	if s.onUTXOs != nil {
		s.onUTXOs(ids)
	}
	return rows, err
}

func (s *releaseHookStore) RelinquishOutput(ctx context.Context, basket, txid string, vout uint32) error {
	err := s.reconcileStore.RelinquishOutput(ctx, basket, txid, vout)
	if s.after != nil {
		s.after(txid)
	}
	return err
}

// releaseTiming is when the conflict's block is replaced: never, during the
// fundable-index read that precedes T's releases, right after T's first
// release, or right after its last one.
type releaseTiming string

const (
	blockStable     releaseTiming = "stable headers"
	blockDuringRead releaseTiming = "replaced during the fundable read"
	blockAfterFirst releaseTiming = "replaced after the first release"
	blockAfterLast  releaseTiming = "replaced after the last release"
)

var releaseTimings = []releaseTiming{blockStable, blockDuringRead, blockAfterFirst, blockAfterLast}

// moveBlockAt hooks the release loop so the block at height is replaced at
// timing, for T's outputs (first is one of them). It reports whether the
// move ran.
func (h *reconcileHarness) moveBlockAt(timing releaseTiming, height uint32, T string, first uint) func() bool {
	store := &releaseHookStore{reconcileStore: h.r.store}
	h.r.store = store
	moved := false
	move := once(func() { moved = true; h.orphan(height) })
	switch timing {
	case blockDuringRead:
		store.onUTXOs = func(ids []uint) {
			if slices.Contains(ids, first) {
				move()
			}
		}
	case blockAfterFirst, blockAfterLast:
		calls := 0
		store.after = func(txid string) {
			if txid == T {
				calls++
			}
			if txid == T && (timing == blockAfterFirst || calls == 2) {
				move()
			}
		}
	}
	return func() bool { return moved }
}

// checkRelease checks one cycle's release of T's two outputs at timing:
// stable headers release both; a block replaced during the read releases
// none; one replaced after the first release leaves the second listed; one
// replaced after the last release has released both. A move is counted
// conflict_moved, wantMoved times in all, and keeps T unsettled unless
// settledAfterLast says a move after the last release leaves nothing to do.
func (h *reconcileHarness) checkRelease(timing releaseTiming, out cycleOutcome, moved bool, outs []uint, wantMoved int, settledAfterLast bool) {
	h.t.Helper()
	wantCalls := map[releaseTiming]int{blockStable: 2, blockDuringRead: 0, blockAfterFirst: 1, blockAfterLast: 2}[timing]
	wantListed := []bool{false, false}
	switch timing {
	case blockDuringRead:
		wantListed = []bool{true, true}
	case blockAfterFirst:
		wantListed = []bool{false, true}
	}
	if timing == blockStable {
		wantMoved = 0
	}
	if moved != (timing != blockStable) {
		h.t.Fatalf("the block move ran %v", moved)
	}
	if got := h.relinquishCalls(); got != wantCalls {
		h.t.Fatalf("%d releases, want %d", got, wantCalls)
	}
	for i, id := range outs {
		if h.listed(id) != wantListed[i] {
			h.t.Fatalf("output %d listed %v, want %v", i, h.listed(id), wantListed[i])
		}
	}
	if out.counts.ConflictMoved != wantMoved || out.counts.Relinquished != wantCalls {
		h.t.Fatalf("conflict_moved %d (want %d), relinquished %d (want %d)", out.counts.ConflictMoved, wantMoved,
			out.counts.Relinquished, wantCalls)
	}
	if timing != blockStable && !(timing == blockAfterLast && settledAfterLast) && h.r.Snapshot().Settled {
		h.t.Fatal("a release stopped by a moved block must keep the wallet unsettled")
	}
}

// TestReconcileReleaseHoldsTheBlockAtEachWrite: a failed one-input B, no
// record, spending a coin a conflict X spends six deep. The backfill proves
// B dead, writes its record and releases its two listed outputs in one
// cycle; X's block is replaced during the read before the releases, or
// right after the first one.
func TestReconcileReleaseHoldsTheBlockAtEachWrite(t *testing.T) {
	for _, timing := range releaseTimings {
		t.Run(string(timing), func(t *testing.T) {
			h := newReconcileHarness(t, ReconcileConfig{})
			coin := randomOutpoint(5700)
			height := h.svc.headerStore.Tip() + 1
			h.spends.spentBy(coin.key(), h.mineConflict(6), true)
			B := h.addFailed(h.spendTx(coin))
			outs := []uint{h.addOutput(B, 0, "default", true), h.addOutput(B, 1, "default", true)}
			moved := h.moveBlockAt(timing, height, B, outs[0])
			out := h.cycle()
			h.checkRelease(timing, out, moved(), outs, 1, false)
			if record, err := readDeadRecord(context.Background(), h.store, B); err != nil || record == nil {
				t.Fatalf("B's record %+v (%v): the record stays for a later cycle", record, err)
			}
		})
	}
}

// TestReconcileRecordedReleaseHoldsTheBlockAtEachWrite: the same through the
// recorded-row path, for a B whose dead record names X.
func TestReconcileRecordedReleaseHoldsTheBlockAtEachWrite(t *testing.T) {
	for _, timing := range releaseTimings {
		t.Run(string(timing), func(t *testing.T) {
			h := newReconcileHarness(t, ReconcileConfig{})
			height := h.svc.headerStore.Tip() + 1
			X := h.mineConflict(6)
			B := h.addFailed(h.spendTx(randomOutpoint(5710)))
			if err := writeDeadRecord(context.Background(), h.store, B, DeadTxRecord{Root: X, Depth: 6}); err != nil {
				t.Fatal(err)
			}
			outs := []uint{h.addOutput(B, 0, "default", true), h.addOutput(B, 1, "default", true)}
			moved := h.moveBlockAt(timing, height, B, outs[0])
			out := h.cycle()
			h.checkRelease(timing, out, moved(), outs, 1, false)
		})
	}
}

// TestReconcileFastReleaseHoldsTheBlockAtEachWrite: the same through the
// release right after the failure lands, for a pending B. A move there is
// counted once, and, while an output is left listed, the backfill's re-check
// of B's record in the same cycle, which releases nothing, once more. A move
// after the last release leaves nothing listed: it is counted once, and the
// fast path's count, as before, does not unsettle B.
func TestReconcileFastReleaseHoldsTheBlockAtEachWrite(t *testing.T) {
	for _, timing := range releaseTimings {
		t.Run(string(timing), func(t *testing.T) {
			h := newReconcileHarness(t, ReconcileConfig{})
			coin := randomOutpoint(5720)
			height := h.svc.headerStore.Tip() + 1
			h.spends.spentBy(coin.key(), h.mineConflict(6), true)
			B := h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
			outs := []uint{h.addOutput(B, 0, "default", true), h.addOutput(B, 1, "default", true)}
			moved := h.moveBlockAt(timing, height, B, outs[0])
			out := h.cycle()
			if h.store.status(B) != wdk.TxStatusFailed {
				t.Fatalf("status %s", h.store.status(B))
			}
			wantMoved := 2
			if timing == blockAfterLast {
				wantMoved = 1
			}
			h.checkRelease(timing, out, moved(), outs, wantMoved, true)
		})
	}
}

// TestReconcileSkippedLayoutReleaseHoldsTheBlockAtEachWrite: the review's
// layout, failed rows A, C, B (batch 2, lookups 7): A spends U and V, C
// spends A and is marked on the cold pass, B spends U, V and W and keeps
// two listed outputs. W is then spent by X, six deep. In the accelerated
// cycle C is skipped, B shares A's spend checks, is proven dead on X's
// checked proof and released; X's block is replaced during the read before
// B's releases, or right after the first one.
func TestReconcileSkippedLayoutReleaseHoldsTheBlockAtEachWrite(t *testing.T) {
	for _, timing := range releaseTimings {
		t.Run(string(timing), func(t *testing.T) {
			h := newReconcileHarness(t, ReconcileConfig{Batch: 2, Lookups: 7})
			store := h.counting()
			shared := []outpoint{randomOutpoint(5730), randomOutpoint(5731)}
			for _, in := range shared {
				h.spends.unspent(in.key())
			}
			w := randomOutpoint(5732)
			h.markedChain(2, shared...)
			B := h.addFailed(h.spendTx(append(append([]outpoint(nil), shared...), w)...))
			outs := []uint{h.addOutput(B, 0, "default", true), h.addOutput(B, 1, "default", true)}
			start := time.Now()
			h.fillPass(store, start, 0) // marks C; W still unknown
			height := h.svc.headerStore.Tip() + 1
			h.spends.spentBy(w.key(), h.mineConflict(6), true)
			moved := h.moveBlockAt(timing, height, B, outs[0])
			h.clockAll(start, 3)
			out := h.cycle()
			if out.counts.BackfillTerminalSkipped != 1 {
				t.Fatalf("skipped %d, want C", out.counts.BackfillTerminalSkipped)
			}
			h.checkRelease(timing, out, moved(), outs, 1, false)
			if record, err := readDeadRecord(context.Background(), h.store, B); err != nil || record == nil {
				t.Fatalf("B's record %+v (%v)", record, err)
			}
		})
	}
}
