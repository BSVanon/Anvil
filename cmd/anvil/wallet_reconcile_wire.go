package main

import (
	"time"

	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
)

// wireWalletReconcile starts the wallet reconciler when [wallet] reconcile is
// on. Its spend checks use a watcher of their own (no Run loop) over the
// process-wide provider gates and script verifier, as the spent route does.
func (rt *nodeRuntime) wireWalletReconcile(nodeWallet *anvilwallet.NodeWallet, spends *spendVerification) {
	cfg := rt.cfg
	if nodeWallet == nil || !cfg.Wallet.Reconcile {
		return
	}
	checker := newSpentRouteWiring(cfg.Spent, spends, rt.logger).checker
	err := nodeWallet.StartReconcile(anvilwallet.ReconcileConfig{
		MinAge:        time.Duration(cfg.Wallet.ReconcileMinAgeSecs) * time.Second,
		ConflictDepth: cfg.Wallet.ReconcileConflictDepth,
		Batch:         cfg.Wallet.ReconcileBatch,
		Lookups:       cfg.Wallet.ReconcileLookups,
		Verdicts:      cfg.Wallet.ReconcileVerdicts,
		Workers:       cfg.Wallet.ReconcileWorkers,
		Interval:      time.Duration(cfg.Wallet.ReconcileIntervalSecs) * time.Second,
	}, checker)
	if err != nil {
		warnStartupError(rt.logger, "wallet reconciler not started", err)
	}
}
