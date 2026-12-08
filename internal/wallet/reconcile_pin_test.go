package wallet

import (
	"context"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// hookedStore is the fake store with hooks at chosen calls, to move the
// chain between a decision and its write.
type hookedStore struct {
	*fakeReconcileStore
	onSet         func(key string)
	onStatus      func()
	onFailedCount func()
}

func (s *hookedStore) SetKeyValue(ctx context.Context, key string, value []byte) error {
	if s.onSet != nil {
		s.onSet(key)
	}
	return s.fakeReconcileStore.SetKeyValue(ctx, key, value)
}

func (s *hookedStore) ProcessExternalTxStatusUpdate(ctx context.Context, ev wdk.BroadcastStatusEvent) ([]wdk.TxSynchronizedStatus, error) {
	statuses, err := s.fakeReconcileStore.ProcessExternalTxStatusUpdate(ctx, ev)
	if s.onStatus != nil {
		s.onStatus()
	}
	return statuses, err
}

func (s *hookedStore) FailedCount(ctx context.Context) (int64, error) {
	if s.onFailedCount != nil {
		s.onFailedCount()
	}
	return s.fakeReconcileStore.FailedCount(ctx)
}

func (h *reconcileHarness) hooked() *hookedStore {
	store := &hookedStore{fakeReconcileStore: h.store}
	h.r.store = store
	return store
}

// orphan rolls the local chain back below height and grows a longer branch
// of other blocks in its place: the block at height is no longer the one a
// proof named.
func (h *reconcileHarness) orphan(height uint32) {
	h.t.Helper()
	tip := h.svc.headerStore.Tip()
	if err := h.svc.headerStore.Rollback(height - 1); err != nil {
		h.t.Fatal(err)
	}
	for i := height; i <= tip+1; i++ {
		addStatusHeader(h.t, h.svc, &chainhash.Hash{0xaa, byte(i), byte(i >> 8)})
	}
}

// once runs f the first time only.
func once(f func()) func() {
	done := false
	return func() {
		if !done {
			done = true
			f()
		}
	}
}

// seenSpender is a pending row seen by a source that spends coin, whose
// spend by X the pending pass reads, caching X's checked proof for the cycle.
func (h *reconcileHarness) seenSpender(coin outpoint) {
	P := h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
	h.ev.set(P, arcSaid("SEEN_ON_NETWORK"))
}

// TestReconcileConflictPinHoldsAtEveryWrite: the conflict's block moves
// between the decision and the write at each site that writes for a direct
// conflict. Nothing is written, nothing is released, the row stays
// unsettled, and the skip is counted conflict_moved.
func TestReconcileConflictPinHoldsAtEveryWrite(t *testing.T) {
	t.Run("failure verdict", func(t *testing.T) {
		h := newReconcileHarness(t, ReconcileConfig{})
		coin := randomOutpoint(780)
		height := h.svc.headerStore.Tip() + 1
		h.spends.spentBy(coin.key(), h.mineConflict(6), true)
		T := h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
		move := once(func() { h.orphan(height) })
		h.hooked().onSet = func(key string) {
			if key == reconcileCursorKey {
				move() // the dirty mark, written after the decision and before the apply
			}
		}
		out := h.cycle()
		if out.counts.ConflictMoved != 1 || out.counts.FailedConflict != 0 || h.store.status(T) != wdk.TxStatusUnproven {
			t.Fatalf("counts %+v status %s", out.counts, h.store.status(T))
		}
		if len(h.store.events) != 0 || len(h.kvWithPrefix(reconcileDeadPrefix)) != 0 {
			t.Fatalf("written: events %d records %v", len(h.store.events), h.kvWithPrefix(reconcileDeadPrefix))
		}
		if h.r.Snapshot().Settled {
			t.Fatal("a skipped verdict must keep the wallet unsettled")
		}
	})
	t.Run("failure verdict, chain moves after the record", func(t *testing.T) {
		h := newReconcileHarness(t, ReconcileConfig{})
		coin := randomOutpoint(786)
		height := h.svc.headerStore.Tip() + 1
		h.spends.spentBy(coin.key(), h.mineConflict(6), true)
		T := h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
		move := once(func() { h.orphan(height) })
		h.hooked().onSet = func(key string) {
			if strings.HasPrefix(key, reconcileDeadPrefix) {
				move()
			}
		}
		out := h.cycle()
		if out.counts.ConflictMoved != 1 || h.store.status(T) != wdk.TxStatusUnproven || len(h.store.events) != 0 {
			t.Fatalf("counts %+v status %s events %d", out.counts, h.store.status(T), len(h.store.events))
		}
	})
	t.Run("backfill record, chain moves after the record", func(t *testing.T) {
		h := newReconcileHarness(t, ReconcileConfig{})
		coin := randomOutpoint(787)
		height := h.svc.headerStore.Tip() + 1
		h.spends.spentBy(coin.key(), h.mineConflict(6), true)
		T := h.addFailed(h.spendTx(coin))
		change := h.addOutput(T, 0, "default", true)
		move := once(func() { h.orphan(height) })
		h.hooked().onSet = func(key string) {
			if strings.HasPrefix(key, reconcileDeadPrefix) {
				move()
			}
		}
		out := h.cycle()
		if out.counts.ConflictMoved != 1 || h.relinquishCalls() != 0 || !h.listed(change) {
			t.Fatalf("counts %+v calls %d listed %v", out.counts, h.relinquishCalls(), h.listed(change))
		}
	})
	t.Run("release right after the failure", func(t *testing.T) {
		h := newReconcileHarness(t, ReconcileConfig{})
		coin := randomOutpoint(781)
		height := h.svc.headerStore.Tip() + 1
		h.spends.spentBy(coin.key(), h.mineConflict(6), true)
		T := h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
		change := h.addOutput(T, 0, "default", true)
		h.hooked().onStatus = once(func() { h.orphan(height) })
		out := h.cycle()
		if h.store.status(T) != wdk.TxStatusFailed {
			t.Fatalf("status %s", h.store.status(T))
		}
		// The fast release and the backfill's release, both skipped.
		if out.counts.ConflictMoved != 2 || out.counts.Relinquished != 0 || h.relinquishCalls() != 0 || !h.listed(change) {
			t.Fatalf("counts %+v calls %d listed %v", out.counts, h.relinquishCalls(), h.listed(change))
		}
	})
	t.Run("backfill record", func(t *testing.T) {
		h := newReconcileHarness(t, ReconcileConfig{})
		coin := randomOutpoint(782)
		height := h.svc.headerStore.Tip() + 1
		h.spends.spentBy(coin.key(), h.mineConflict(6), true)
		h.seenSpender(coin)
		T := h.addFailed(h.spendTx(coin))
		change := h.addOutput(T, 0, "default", true)
		h.hooked().onFailedCount = once(func() { h.orphan(height) })
		out := h.cycle()
		if out.counts.ConflictMoved != 1 || out.counts.BackfillProven != 0 || h.relinquishCalls() != 0 || !h.listed(change) {
			t.Fatalf("counts %+v calls %d listed %v", out.counts, h.relinquishCalls(), h.listed(change))
		}
		if records := h.kvWithPrefix(reconcileDeadPrefix); len(records) != 0 {
			t.Fatalf("records %v", records)
		}
		if snap := h.r.Snapshot(); snap.Settled || snap.BackfillUnsettled != 1 {
			t.Fatalf("snapshot %+v", snap)
		}
	})
	t.Run("backfill release of a recorded row", func(t *testing.T) {
		h := newReconcileHarness(t, ReconcileConfig{})
		coin := randomOutpoint(783)
		height := h.svc.headerStore.Tip() + 1
		X := h.mineConflict(6)
		h.spends.spentBy(coin.key(), X, true)
		h.seenSpender(coin)
		T := h.addFailed(h.spendTx(randomOutpoint(784)))
		if err := writeDeadRecord(context.Background(), h.store, T, DeadTxRecord{Root: X, Depth: 6}); err != nil {
			t.Fatal(err)
		}
		change := h.addOutput(T, 0, "default", true)
		h.hooked().onFailedCount = once(func() { h.orphan(height) })
		out := h.cycle()
		if out.counts.ConflictMoved != 1 || out.counts.Relinquished != 0 || h.relinquishCalls() != 0 || !h.listed(change) {
			t.Fatalf("counts %+v calls %d listed %v", out.counts, h.relinquishCalls(), h.listed(change))
		}
		if snap := h.r.Snapshot(); snap.Settled || snap.BackfillUnsettled != 1 {
			t.Fatalf("snapshot %+v", snap)
		}
	})
}

// TestReconcileRecordedReleaseNeedsTheConflictDepth: a failed T whose dead
// record names a direct conflict that is now shallower than the conflict
// depth keeps its outputs listed.
func TestReconcileRecordedReleaseNeedsTheConflictDepth(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	T := h.addFailed(h.spendTx(randomOutpoint(785)))
	if err := writeDeadRecord(context.Background(), h.store, T, DeadTxRecord{Root: h.mineConflict(3), Depth: 6}); err != nil {
		t.Fatal(err)
	}
	change := h.addOutput(T, 0, "default", true)
	out := h.cycle()
	if out.counts.ConflictMoved != 1 || out.counts.Relinquished != 0 || h.relinquishCalls() != 0 || !h.listed(change) {
		t.Fatalf("counts %+v calls %d listed %v", out.counts, h.relinquishCalls(), h.listed(change))
	}
	if snap := h.r.Snapshot(); snap.Settled || snap.BackfillUnsettled != 1 {
		t.Fatalf("snapshot %+v", snap)
	}
}
