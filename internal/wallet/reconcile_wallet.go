package wallet

import (
	"context"
	"errors"
	"sync"
)

// nodeReconcile is the NodeWallet's handle on its reconciler.
type nodeReconcile struct {
	lines       *reconcileLineCounter // marked toolbox and services log lines
	scanned     chan struct{}         // closed after the first scan pass
	scannedOnce sync.Once

	mu         sync.Mutex
	reconciler *Reconciler
	onDead     DeadTxHandler
	stop       context.CancelFunc
	done       chan struct{}
}

func newNodeReconcile() *nodeReconcile {
	return &nodeReconcile{lines: &reconcileLineCounter{}, scanned: make(chan struct{})}
}

// markScanned records that the first scan pass is over.
func (n *nodeReconcile) markScanned() {
	if n != nil {
		n.scannedOnce.Do(func() { close(n.scanned) })
	}
}

// StartReconcile starts the wallet reconciler: it checks the wallet's
// pending transactions against the chain, completes mined ones with a
// header-checked proof, and fails ones proven dead. spends is the
// script-verified spend check (a *spendwatch.Watcher). The reconciler's
// verdicts answer the wallet services' status queries first (the status
// override). It stops when the wallet closes.
func (nw *NodeWallet) StartReconcile(cfg ReconcileConfig, spends SpendChecker) error {
	if nw == nil || nw.provider == nil || nw.services == nil || nw.reconcile == nil {
		return errors.New("no wallet storage")
	}
	n := nw.reconcile
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.reconciler != nil {
		return errors.New("wallet reconciler already started")
	}
	r := newReconciler(nw.reconcileStore(), nw.services, spends, cfg, n.lines, nw.logger)
	if hs := nw.services.headerStore; hs != nil {
		r.tips = hs.SubscribeTip
		// Reorg handling (reconcile_reorg.go). Its pass shares the cycle,
		// so the verdict cache holds a batch more.
		r.reorgs, r.reorgStore = hs.SubscribeReorg, nw.reconcileStore()
		r.cache = newReconcileVerdictCache(2*r.cfg.Batch + r.cfg.Workers)
	}
	r.setDeadHandler(n.onDead)
	if r.cache == nil { // never a typed nil into the override
		return errors.New("wallet reconciler has no verdict cache")
	}
	nw.SetStatusOverride(r.cache)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	n.reconciler, n.stop, n.done = r, cancel, done
	var scanned <-chan struct{}
	if nw.scanner != nil {
		scanned = n.scanned
	}
	go func() {
		defer close(done)
		r.run(ctx, scanned)
	}()
	return nil
}

// SetDeadTxHandler sets the handler told of every transaction the
// reconciler fails as dead; nil removes it.
func (nw *NodeWallet) SetDeadTxHandler(h DeadTxHandler) {
	if nw == nil || nw.reconcile == nil {
		return
	}
	n := nw.reconcile
	n.mu.Lock()
	defer n.mu.Unlock()
	n.onDead = h
	if n.reconciler != nil {
		n.reconciler.setDeadHandler(h)
	}
}

// ReconcileSnapshot returns the reconciler's published state: counts only.
// Enabled is false when the reconciler was not started.
func (nw *NodeWallet) ReconcileSnapshot() ReconcileSnapshot {
	if nw == nil || nw.reconcile == nil {
		return ReconcileSnapshot{}
	}
	nw.reconcile.mu.Lock()
	r := nw.reconcile.reconciler
	nw.reconcile.mu.Unlock()
	if r == nil {
		return ReconcileSnapshot{}
	}
	return r.Snapshot()
}

// stopReconcile stops the reconciler and waits for its cycle to end, before
// the storage it writes to is closed. The status override is removed.
func (nw *NodeWallet) stopReconcile() {
	if nw == nil || nw.reconcile == nil {
		return
	}
	n := nw.reconcile
	n.mu.Lock()
	stop, done := n.stop, n.done
	n.mu.Unlock()
	if stop == nil {
		return
	}
	stop()
	<-done
	nw.SetStatusOverride(nil)
}
