package wallet

import (
	"context"
	"errors"
	"testing"
	"time"
)

// storedTerminalCount is the stored count, and whether one is stored.
func (h *reconcileHarness) storedTerminalCount() (int64, bool) {
	h.t.Helper()
	h.store.mu.Lock()
	_, ok := h.store.kv[reconcileTerminalCount]
	h.store.mu.Unlock()
	count, err := readTerminalCount(context.Background(), h.store)
	if err != nil {
		h.t.Fatal(err)
	}
	return count, ok
}

// TestReconcileTerminalCountIsWrittenByTheNextFullPass is fix 3 item 3: a
// full pass compares its count with the count last stored, never with an
// estimate. A resumed pass's figure is display only, so the full pass after
// it writes its count; and a count whose write failed is written by the
// next full pass.
func TestReconcileTerminalCountIsWrittenByTheNextFullPass(t *testing.T) {
	t.Run("after a resumed pass", func(t *testing.T) {
		h := newReconcileHarness(t, ReconcileConfig{Batch: 1})
		_, members, _ := h.deadChains(1, 6, 5500)
		start := time.Now()
		h.clockAll(start, 0)
		h.cycle() // the unmarked root, then the cursor write: no count stored yet
		h.reopen(ReconcileConfig{Batch: 1})
		store := h.counting()
		h.fillPass(store, start, 0) // resumed over the members, which it marks
		if _, ok := h.storedTerminalCount(); ok {
			t.Fatal("a resumed pass stored its count")
		}
		h.fillPass(store, start, 3) // a full pass skips them
		if count, ok := h.storedTerminalCount(); !ok || count != int64(len(members)) {
			t.Fatalf("stored count %d (%v), want the %d members", count, ok, len(members))
		}
		h.reopen(ReconcileConfig{Batch: 1})
		h.r.markRestartRecheck(context.Background(), true)
		if got := h.r.Snapshot().BackfillTerminal; got != int64(len(members)) {
			t.Fatalf("the restart seeded %d terminal rows, want %d", got, len(members))
		}
	})
	t.Run("after a failed write", func(t *testing.T) {
		h := newReconcileHarness(t, ReconcileConfig{})
		store := h.counting()
		_, members, _ := h.deadChains(2, 6, 5510)
		failing := true
		h.store.setFail = func(key string) error {
			if failing && key == reconcileTerminalCount {
				return errors.New("count write failed")
			}
			return nil
		}
		start := time.Now()
		h.fillPass(store, start, 0) // marks the members; the count write fails
		if _, ok := h.storedTerminalCount(); ok {
			t.Fatal("a failed count write stored a count")
		}
		failing = false
		h.fillPass(store, start, 3)
		if count, ok := h.storedTerminalCount(); !ok || count != int64(len(members)) {
			t.Fatalf("stored count %d (%v), want the %d members", count, ok, len(members))
		}
	})
}

// kvFaultStore fails reads of the key named in failGet, getFails times.
type kvFaultStore struct {
	*countingStore
	failGet  string
	getFails int
}

func (s *kvFaultStore) GetKeyValue(ctx context.Context, key string) ([]byte, bool, error) {
	if key == s.failGet && s.getFails > 0 {
		s.getFails--
		return nil, false, errors.New("transient read failure")
	}
	return s.countingStore.GetKeyValue(ctx, key)
}

// TestReconcileTerminalMarkYieldsToALiveHold is fix 3 item 4: a marked T
// examined anyway while its mark survives (a transient mark read error, or a
// failed tombstone write) gets a live hold from its proof. The proof goes
// before the hold runs out, with T's parent still failed: T is counted by
// its live hold as on the base (failed_live), not skipped as failed_unproven.
func TestReconcileTerminalMarkYieldsToALiveHold(t *testing.T) {
	for _, variant := range []string{"mark read error", "tombstone write error"} {
		t.Run(variant, func(t *testing.T) {
			h := newReconcileHarness(t, ReconcileConfig{})
			store := h.counting()
			faults := &kvFaultStore{countingStore: store}
			h.r.store = faults
			_, members, _ := h.deadChains(1, 3, 5520)
			T := members[0]
			start := time.Now()
			h.fillPass(store, start, 0)
			if h.terminalMarkOf(T) == nil {
				t.Fatal("T was not marked")
			}
			setPath := func(path []byte) {
				h.store.mu.Lock()
				h.store.known[T].MerklePath = path
				h.store.mu.Unlock()
			}
			setPath([]byte{1})
			if variant == "mark read error" {
				faults.failGet, faults.getFails = reconcileTerminalPrefix+T, 1
			} else {
				h.store.setFail = func(key string) error {
					if key == reconcileTerminalPrefix+T {
						return errors.New("tombstone write failed")
					}
					return nil
				}
			}
			before := h.r.Snapshot().Totals
			h.fillPass(store, start, 3)
			after := h.r.Snapshot().Totals
			if after.FailedLive-before.FailedLive != 1 || h.terminalMarkOf(T) == nil {
				t.Fatalf("T's proof: failed_live %d, mark %v; want 1 and the mark kept by the fault",
					after.FailedLive-before.FailedLive, h.terminalMarkOf(T))
			}
			setPath(nil)
			h.store.setFail = nil
			before = after
			h.fillPass(store, start.Add(time.Minute), 3) // T's live hold still runs
			after = h.r.Snapshot().Totals
			if after.FailedLive-before.FailedLive != 1 {
				t.Fatalf("under its live hold T counted failed_live %d, failed_unproven %d: want failed_live 1 as on the base",
					after.FailedLive-before.FailedLive, after.FailedUnproven-before.FailedUnproven)
			}
		})
	}
	t.Run("twin hold", func(t *testing.T) { // fix 4: a held twin comes first too
		h := newReconcileHarness(t, ReconcileConfig{})
		store := h.counting()
		_, members, _ := h.deadChains(1, 3, 5525)
		T := members[0]
		start := time.Now()
		h.fillPass(store, start, 0)
		if h.terminalMarkOf(T) == nil {
			t.Fatal("T was not marked")
		}
		h.clockAll(start, 3)
		h.r.backoff.fail(fillTwinKey(T)) // as when T was found a malleated twin
		before := h.r.Snapshot().Totals
		h.fillPass(store, start, 3)
		after := h.r.Snapshot().Totals
		if after.Malleated-before.Malleated != 1 || h.terminalMarkOf(T) == nil {
			t.Fatalf("under its twin hold T counted malleated %d, mark %v: want 1 and the mark kept",
				after.Malleated-before.Malleated, h.terminalMarkOf(T))
		}
		if skipped := after.BackfillTerminalSkipped - before.BackfillTerminalSkipped; skipped != len(members)-1 {
			t.Fatalf("%d skipped, want only T's child", skipped)
		}
	})
}

// TestReconcileTerminalMarkMustNameEveryParent is fix 3 item 5: a damaged
// but readable mark that names only P of T's parents P and Q does not hide
// Q's dead record: T's inputs no longer match the mark, so T is examined,
// not skipped.
func TestReconcileTerminalMarkMustNameEveryParent(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	store := h.counting()
	p, q := randomOutpoint(5530), randomOutpoint(5531)
	h.spends.unspent(p.key())
	h.spends.unspent(q.key())
	P, Q := h.addFailed(h.spendTx(p)), h.addFailed(h.spendTx(q))
	pOut, qOut := h.addOutput(P, 0, "", false), h.addOutput(Q, 0, "", false)
	T := h.addFailed(h.spendTx(outpoint{txid: P}, outpoint{txid: Q}))
	h.spentBy(pOut, h.rowID(T))
	h.spentBy(qOut, h.rowID(T))
	h.addOutput(T, 0, "default", true)
	start := time.Now()
	h.fillPass(store, start, 0)
	if mark := h.terminalMarkOf(T); mark == nil || len(mark.Parents) != 2 {
		t.Fatalf("T's mark %+v, want both parents", mark)
	}
	ctx := context.Background()
	if err := writeTerminalMark(ctx, h.store, T, terminalMark{Version: reconcileTerminalVersion, Parents: []string{P}}); err != nil {
		t.Fatal(err)
	}
	if err := writeDeadRecord(ctx, h.store, Q, DeadTxRecord{Root: h.mineConflict(6), Depth: 6}); err != nil {
		t.Fatal(err)
	}
	before := h.r.Snapshot().Totals
	h.fillPass(store, start, 3)
	after := h.r.Snapshot().Totals
	if after.BackfillTerminalSkipped != before.BackfillTerminalSkipped || h.terminalMarkOf(T) != nil {
		t.Fatalf("T was skipped on a mark missing a parent: skipped %d, mark %+v",
			after.BackfillTerminalSkipped-before.BackfillTerminalSkipped, h.terminalMarkOf(T))
	}
}

// TestReconcileWideParentSetIsNeverMarked is fix 3 item 6: a failed T whose
// inputs spend 33 distinct failed wallet parents, none with a record, is
// past the mark's parent bound. It is never marked and no mark is written
// for it: it is examined every pass, at the base's cost (a batch slot, no
// lookup).
func TestReconcileWideParentSetIsNeverMarked(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	store := h.counting()
	coin := randomOutpoint(5540)
	h.spends.unspent(coin.key())
	G := h.addFailed(h.spendTx(coin))
	var inputs []outpoint
	for i := 0; i < 33; i++ { // 33 distinct sources: the documented bound is 32
		out := h.addOutput(G, uint32(i), "", false)
		parent := h.addFailed(h.spendTx(outpoint{txid: G, vout: uint32(i)}))
		h.spentBy(out, h.rowID(parent))
		inputs = append(inputs, outpoint{txid: parent})
	}
	T := h.addFailed(h.spendTx(inputs...))
	for _, in := range inputs {
		h.spentBy(h.addOutput(in.txid, 0, "", false), h.rowID(T))
	}
	h.addOutput(T, 0, "default", true)
	writes := 0
	h.store.setFail = func(key string) error {
		if key == reconcileTerminalPrefix+T {
			writes++
		}
		return nil
	}
	start := time.Now()
	for pass := 0; pass < 3; pass++ {
		before := h.r.Snapshot().Totals
		h.fillPass(store, start, 3*pass)
		after := h.r.Snapshot().Totals
		skipped := after.BackfillTerminalSkipped - before.BackfillTerminalSkipped
		if pass > 0 && skipped != len(inputs) {
			t.Fatalf("pass %d skipped %d, want the %d parents only", pass, skipped, len(inputs))
		}
		if examined := after.BackfillExamined - before.BackfillExamined; examined != len(inputs)+2 {
			t.Fatalf("pass %d went past %d rows, want %d", pass, examined, len(inputs)+2)
		}
		if lookups := after.Lookups - before.Lookups; pass > 0 && lookups > 4 {
			t.Fatalf("pass %d used %d lookups, want only the root's", pass, lookups)
		}
	}
	if writes != 0 || h.terminalMarkOf(T) != nil {
		t.Fatalf("%d mark writes for T, mark %+v: want none", writes, h.terminalMarkOf(T))
	}
}
