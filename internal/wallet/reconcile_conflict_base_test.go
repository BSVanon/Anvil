package wallet

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

func TestReconcileConflictAfterHeldStatusRollback(t *testing.T) {
	p := newPhantomWallet(t)
	r := p.reconciler(t)
	hs := p.nw.services.headerStore
	tip := hs.Tip()
	var once sync.Once
	var rollbackErr error
	p.nw.SetStatusOverride(overrideFunc(func(id string) (wdk.TxStatusDetail, bool) {
		if id == p.F && verdictHeld(r.cache, id) {
			once.Do(func() { rollbackErr = hs.Rollback(tip - 1) })
		}
		return r.cache.StatusFor(id)
	}))
	r.cycle(t.Context())
	if hs.Tip() != tip-1 || rollbackErr != nil {
		t.Fatalf("rollback during the held status lookup did not land: tip=%d, err=%v", hs.Tip(), rollbackErr)
	}
	status, count := p.status(t, p.F), r.Snapshot().Cycle.FailedConflict
	if status != wdk.TxStatusFailed || count != 1 {
		t.Fatalf("base conflict outcome = failed and one conflict, got %s and %d", status, count)
	}
}

func verdictHeld(cache *reconcileVerdictCache, id string) bool {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	return cache.entries[id].held
}

type conflictCleanupObserver struct {
	reconcileStore
	observe func(*entity.Transaction)
}

func (s conflictCleanupObserver) WalletTxs(ctx context.Context, ids []string) (map[string]*entity.Transaction, error) {
	rows, err := s.reconcileStore.WalletTxs(ctx, ids)
	if len(ids) == 1 && err == nil {
		s.observe(rows[ids[0]])
	}
	return rows, err
}

func TestReconcileDeadVerdictHeldThroughCleanupAndNotification(t *testing.T) {
	p := newPhantomWallet(t)
	r := p.reconciler(t)
	p.nw.SetStatusOverride(r.cache)
	cleanupHeld, notifiedHeld := false, false
	r.store = conflictCleanupObserver{r.store, func(row *entity.Transaction) {
		if row != nil && row.TxID != nil && *row.TxID == p.F && row.Status == wdk.TxStatusFailed {
			cleanupHeld = cleanupHeld || verdictHeld(r.cache, p.F)
		}
	}}
	r.setDeadHandler(func(_ context.Context, id string, _ DeadTxRecord) {
		if id == p.F {
			notifiedHeld = verdictHeld(r.cache, id)
		}
	})
	r.cycle(t.Context())
	if !cleanupHeld || !notifiedHeld || verdictHeld(r.cache, p.F) {
		t.Fatalf("verdict hold at cleanup=%t, notification=%t, after cycle=%t", cleanupHeld, notifiedHeld, verdictHeld(r.cache, p.F))
	}
}

func TestReconcileDeadVerdictLogsDuplicateHold(t *testing.T) {
	logs := &lockedBuffer{}
	cache := newReconcileVerdictCache(2)
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	cycle := reconcileCycle{r: &Reconciler{cache: cache, logger: logger}}
	txid := strings.Repeat("a", 64)
	if !cache.hold(txid) {
		t.Fatal("could not acquire the first verdict hold")
	}
	defer cache.release(txid, false)
	if cycle.applyDead(t.Context(), &reconcileItem{txid: txid}) || !strings.Contains(logs.String(), "wallet reconcile verdict cache is full") {
		t.Fatalf("second applyDead should refuse and log the occupied verdict: %q", logs.String())
	}
	if strings.Contains(logs.String(), txid) {
		t.Fatalf("the occupied-verdict log carries the txid: %q", logs.String())
	}
}
