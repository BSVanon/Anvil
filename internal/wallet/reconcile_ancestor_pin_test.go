package wallet

import (
	"context"
	"testing"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// deadRecordOf reads txid's dead record, which must exist.
func (h *reconcileHarness) deadRecordOf(txid string) DeadTxRecord {
	h.t.Helper()
	record, err := readDeadRecord(context.Background(), h.store, txid)
	if err != nil || record == nil {
		h.t.Fatalf("no dead record for %s: %v", txid, err)
	}
	return *record
}

// TestReconcileDeadAncestorRestsOnTheRootPin: a DEAD-ANCESTOR write or
// release rests on the root conflict's block. When that block no longer
// holds, no child is recorded, failed or released for it, and each skip is
// counted conflict_moved and left waiting.
func TestReconcileDeadAncestorRestsOnTheRootPin(t *testing.T) {
	t.Run("same backfill page", func(t *testing.T) {
		h := newReconcileHarness(t, ReconcileConfig{})
		coin := randomOutpoint(900)
		height := h.svc.headerStore.Tip() + 1
		h.spends.spentBy(coin.key(), h.mineConflict(6), true)
		T := h.addFailed(h.spendTx(coin))
		h.addOutput(T, 0, "default", true)
		C := h.addFailed(h.spendTx(outpoint{txid: T}))
		change := h.addOutput(C, 0, "default", true)
		move := once(func() { h.orphan(height) })
		h.hooked().onSet = func(key string) {
			if key == reconcileDeadPrefix+T {
				move() // T's record is written; its second check then fails
			}
		}
		out := h.cycle()
		if out.counts.ConflictMoved != 1 || out.counts.FailedUnproven != 1 || out.counts.Relinquished != 0 {
			t.Fatalf("counts %+v", out.counts)
		}
		if records := h.kvWithPrefix(reconcileDeadPrefix); len(records) != 1 || records[reconcileDeadPrefix+T] == "" {
			t.Fatalf("records %v, want T's alone", records)
		}
		if h.relinquishCalls() != 0 || !h.listed(change) {
			t.Fatalf("C released: calls %d listed %v", h.relinquishCalls(), h.listed(change))
		}
	})
	t.Run("across cycles", func(t *testing.T) {
		h := newReconcileHarness(t, ReconcileConfig{})
		coin := randomOutpoint(901)
		height := h.svc.headerStore.Tip() + 1
		X := h.mineConflict(6)
		h.spends.spentBy(coin.key(), X, true)
		T := h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
		C3 := h.addPending(h.spendTx(outpoint{txid: T}), wdk.TxStatusUnproven)
		out := h.cycle()
		if out.counts.FailedConflict != 1 || out.counts.FailedAncestry != 1 {
			t.Fatalf("first cycle %+v", out.counts)
		}
		root, child := h.deadRecordOf(T), h.deadRecordOf(C3)
		if root.RootBlock == "" || root.RootHeight != height || root.Ancestor != "" {
			t.Fatalf("T's record carries no pin of X's block: %+v", root)
		}
		if child.RootBlock != root.RootBlock || child.RootHeight != root.RootHeight || child.Ancestor != T || child.Root != X {
			t.Fatalf("C3's record does not copy T's pin: %+v, T %+v", child, root)
		}

		h.orphan(height)
		C1 := h.addPending(h.spendTx(outpoint{txid: T}), wdk.TxStatusUnproven)
		C2 := h.addFailed(h.spendTx(outpoint{txid: C3}))
		record := DeadTxRecord{Root: X, Depth: 6, Ancestor: C3, RootBlock: root.RootBlock, RootHeight: root.RootHeight}
		if err := writeDeadRecord(context.Background(), h.store, C2, record); err != nil {
			t.Fatal(err)
		}
		change := h.addOutput(C2, 0, "default", true)
		C4 := h.addFailed(h.spendTx(outpoint{txid: T}))
		change4 := h.addOutput(C4, 0, "default", true)
		calls := h.relinquishCalls()
		out = h.cycle()
		if h.store.status(C1) != wdk.TxStatusUnproven || out.counts.FailedAncestry != 0 || out.counts.Errors != 0 {
			t.Fatalf("C1 failed on a moved root: %s, %+v", h.store.status(C1), out.counts)
		}
		if !onlyWaiting(out.unsettled) || out.counts.ConflictMoved < 3 || out.counts.FailedUnproven != 0 {
			t.Fatalf("C1, C2 and C4 not left waiting as conflict_moved: %+v %+v", out.unsettled, out.counts)
		}
		if out.fill == nil || len(out.fill.unsettled) != 2 {
			t.Fatalf("the backfill's moved rows are not unsettled: %+v", out.fill)
		}
		for _, row := range out.fill.unsettled {
			if !row.waiting || row.upstream {
				t.Fatalf("a backfill row not left waiting: %+v", out.fill.unsettled)
			}
		}
		if h.relinquishCalls() != calls || !h.listed(change) || !h.listed(change4) {
			t.Fatalf("outputs released on a moved root: calls %d listed %v %v", h.relinquishCalls(), h.listed(change), h.listed(change4))
		}
		for _, txid := range []string{C1, C4} {
			if got, err := readDeadRecord(context.Background(), h.store, txid); err != nil || got != nil {
				t.Fatalf("a child recorded dead on a moved root: %+v, %v", got, err)
			}
		}
	})
	t.Run("chain moves between a child's decision and its write", func(t *testing.T) {
		h := newReconcileHarness(t, ReconcileConfig{})
		coin := randomOutpoint(904)
		height := h.svc.headerStore.Tip() + 1
		h.spends.spentBy(coin.key(), h.mineConflict(6), true)
		T := h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
		if out := h.cycle(); out.counts.FailedConflict != 1 {
			t.Fatalf("first cycle %+v", out.counts)
		}
		C := h.addPending(h.spendTx(outpoint{txid: T}), wdk.TxStatusUnproven)
		change := h.addOutput(C, 0, "default", true)
		move := once(func() { h.orphan(height) })
		h.hooked().onSet = func(key string) {
			if key == reconcileCursorKey {
				move() // the dirty mark, written after C's decision and before its write
			}
		}
		out := h.cycle()
		if h.store.status(C) != wdk.TxStatusUnproven || out.counts.FailedAncestry != 0 || out.counts.ConflictMoved != 1 {
			t.Fatalf("C failed on a moved root: %s, %+v", h.store.status(C), out.counts)
		}
		if !onlyWaiting(out.unsettled) || !h.listed(change) {
			t.Fatalf("C not left waiting with its outputs: %+v listed %v", out.unsettled, h.listed(change))
		}
		if got, err := readDeadRecord(context.Background(), h.store, C); err != nil || got != nil {
			t.Fatalf("C recorded dead: %+v, %v", got, err)
		}
	})
	t.Run("backfill child, chain moves after its record", func(t *testing.T) {
		h := newReconcileHarness(t, ReconcileConfig{})
		coin := randomOutpoint(905)
		height := h.svc.headerStore.Tip() + 1
		h.spends.spentBy(coin.key(), h.mineConflict(6), true)
		T := h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
		if out := h.cycle(); out.counts.FailedConflict != 1 {
			t.Fatalf("first cycle %+v", out.counts)
		}
		C := h.addFailed(h.spendTx(outpoint{txid: T}))
		change := h.addOutput(C, 0, "default", true)
		move := once(func() { h.orphan(height) })
		h.hooked().onSet = func(key string) {
			if key == reconcileDeadPrefix+C {
				move() // C's record is written; its second check then fails
			}
		}
		calls := h.relinquishCalls()
		out := h.cycle()
		if out.counts.ConflictMoved != 1 || out.counts.Relinquished != 0 || h.relinquishCalls() != calls || !h.listed(change) {
			t.Fatalf("C released on a moved root: %+v calls %d listed %v", out.counts, h.relinquishCalls(), h.listed(change))
		}
	})
	t.Run("toolbox fails a parent whose record outlived its pin", func(t *testing.T) {
		h := newReconcileHarness(t, ReconcileConfig{})
		coin := randomOutpoint(902)
		height := h.svc.headerStore.Tip() + 1
		h.spends.spentBy(coin.key(), h.mineConflict(6), true)
		T := h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
		move := once(func() { h.orphan(height) })
		h.hooked().onSet = func(key string) {
			if key == reconcileDeadPrefix+T {
				move()
			}
		}
		if out := h.cycle(); out.counts.ConflictMoved != 1 || h.store.status(T) != wdk.TxStatusUnproven {
			t.Fatalf("first cycle %+v, T %s", out.counts, h.store.status(T))
		}
		h.deadRecordOf(T) // the record stays
		h.r.store = h.store
		h.failByToolbox(T)
		C := h.addPending(h.spendTx(outpoint{txid: T}), wdk.TxStatusUnproven)
		out := h.cycle()
		if h.store.status(C) != wdk.TxStatusUnproven || out.counts.FailedAncestry != 0 || out.counts.Errors != 0 {
			t.Fatalf("C failed on T's moved record: %s, %+v", h.store.status(C), out.counts)
		}
		if !onlyWaiting(out.unsettled) || out.counts.ConflictMoved < 1 {
			t.Fatalf("C not left waiting as conflict_moved: %+v %+v", out.unsettled, out.counts)
		}
	})
	t.Run("record with no pin", func(t *testing.T) {
		h := newReconcileHarness(t, ReconcileConfig{})
		P := h.addFailed(h.spendTx(randomOutpoint(903)))
		if err := writeDeadRecord(context.Background(), h.store, P, DeadTxRecord{Root: h.mineConflict(6), Depth: 6}); err != nil {
			t.Fatal(err)
		}
		C := h.addPending(h.spendTx(outpoint{txid: P}), wdk.TxStatusUnproven)
		h.ev.set(C, arcSaid("SEEN_ON_NETWORK")) // a sighting of C contradicts no dead parent
		out := h.cycle()
		if h.store.status(C) != wdk.TxStatusUnproven || out.counts.FailedAncestry != 0 || !onlyWaiting(out.unsettled) {
			t.Fatalf("C failed on a pinless record: %s, %+v %+v", h.store.status(C), out.counts, out.unsettled)
		}
		if out.counts.ConflictMoved != 1 || out.counts.Errors != 0 || out.counts.Contradictions != 0 {
			t.Fatalf("C not counted conflict_moved alone: %+v", out.counts)
		}
	})
}

// TestReconcileChildOfAMovedParentWaits: a child decided DEAD-ANCESTOR in
// the same cycle as its parent, whose failure is skipped because the root
// conflict's block moved before the write, is counted conflict_moved and left
// waiting like its parent: never an error, never stuck.
func TestReconcileChildOfAMovedParentWaits(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	coin := randomOutpoint(910)
	height := h.svc.headerStore.Tip() + 1
	h.spends.spentBy(coin.key(), h.mineConflict(6), true)
	T := h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
	C := h.addPending(h.spendTx(outpoint{txid: T}), wdk.TxStatusUnproven)
	move := once(func() { h.orphan(height) })
	h.hooked().onSet = func(key string) {
		if key == reconcileCursorKey {
			move() // the dirty mark, written after both decisions and before the apply
		}
	}
	out := h.cycle()
	if out.counts.ConflictMoved != 2 || out.counts.Errors != 0 || out.counts.FailedAncestry != 0 {
		t.Fatalf("counts %+v", out.counts)
	}
	if h.store.status(T) != wdk.TxStatusUnproven || h.store.status(C) != wdk.TxStatusUnproven {
		t.Fatalf("status T %s C %s", h.store.status(T), h.store.status(C))
	}
	if len(out.unsettled) != 2 {
		t.Fatalf("unsettled %+v", out.unsettled)
	}
	for _, row := range out.unsettled {
		if !row.waiting || row.upstream {
			t.Fatalf("a row not left waiting: %+v", out.unsettled)
		}
	}
}
