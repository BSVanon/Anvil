package config

import "fmt"

// Wallet reconciler defaults. The reconciler checks the node wallet's pending
// transactions against the chain: it stores the proof of each one mined, and
// fails one only on proof that it can never be mined.
const (
	DefaultNodePostAlarmBlocks          = 6
	DefaultWalletReconcileMinAgeSecs    = 3600
	DefaultWalletReconcileConflictDepth = 6
	DefaultWalletReconcileBatch         = 100
	DefaultWalletReconcileLookups       = 50
	DefaultWalletReconcileVerdicts      = 200
	DefaultWalletReconcileWorkers       = 4
	DefaultWalletReconcileIntervalSecs  = 300

	// A conflicting spend needs at least six confirmations before a pending
	// transaction counts as dead: a shallower one can still be reorganised away.
	minWalletReconcileConflictDepth = 6
	// The fewest lookups that let one cycle examine every kind of row: a
	// one-input pending transaction needs 4 (the probe, a proof fetch when a
	// source names a block, the input's spend check, the conflicting spend's
	// proof), a funding sweep 5 (also the coin's fresh check before the
	// re-post), and a failed transaction whose dead record names a direct
	// conflict 3 (the probe, its proof fetch, the conflict's proof).
	minWalletReconcileLookups       = 5
	maxWalletReconcileMinAgeSecs    = 30 * 24 * 3600
	maxWalletReconcileConflictDepth = 1000
	maxWalletReconcileBatch         = 1000
	maxWalletReconcileLookups       = 1000
	maxWalletReconcileVerdicts      = 10000
	maxWalletReconcileWorkers       = 32
	minWalletReconcileIntervalSecs  = 60
	maxWalletReconcileIntervalSecs  = 86400
)

func defaultWalletConfig() WalletConfig {
	return WalletConfig{
		NodePostAlarmBlocks:    DefaultNodePostAlarmBlocks,
		Reconcile:              true,
		ReconcileMinAgeSecs:    DefaultWalletReconcileMinAgeSecs,
		ReconcileConflictDepth: DefaultWalletReconcileConflictDepth,
		ReconcileBatch:         DefaultWalletReconcileBatch,
		ReconcileLookups:       DefaultWalletReconcileLookups,
		ReconcileVerdicts:      DefaultWalletReconcileVerdicts,
		ReconcileWorkers:       DefaultWalletReconcileWorkers,
		ReconcileIntervalSecs:  DefaultWalletReconcileIntervalSecs,
	}
}

// finalizeWalletReconcile refuses a negative or out-of-range reconciler key,
// naming it, and gives a zero its default.
func finalizeWalletReconcile(w *WalletConfig) error {
	if w.NodePostAlarmBlocks == 0 {
		w.NodePostAlarmBlocks = DefaultNodePostAlarmBlocks
	}
	keys := []struct {
		name     string
		value    *int
		def, min int
		max      int
	}{
		{"wallet.reconcile_min_age_secs", &w.ReconcileMinAgeSecs, DefaultWalletReconcileMinAgeSecs, 1, maxWalletReconcileMinAgeSecs},
		{"wallet.reconcile_conflict_depth", &w.ReconcileConflictDepth, DefaultWalletReconcileConflictDepth, minWalletReconcileConflictDepth, maxWalletReconcileConflictDepth},
		{"wallet.reconcile_batch", &w.ReconcileBatch, DefaultWalletReconcileBatch, 1, maxWalletReconcileBatch},
		{"wallet.reconcile_lookups", &w.ReconcileLookups, DefaultWalletReconcileLookups, minWalletReconcileLookups, maxWalletReconcileLookups},
		{"wallet.reconcile_verdicts", &w.ReconcileVerdicts, DefaultWalletReconcileVerdicts, 1, maxWalletReconcileVerdicts},
		{"wallet.reconcile_workers", &w.ReconcileWorkers, DefaultWalletReconcileWorkers, 1, maxWalletReconcileWorkers},
		{"wallet.reconcile_interval_secs", &w.ReconcileIntervalSecs, DefaultWalletReconcileIntervalSecs, minWalletReconcileIntervalSecs, maxWalletReconcileIntervalSecs},
	}
	for _, key := range keys {
		if *key.value < 0 {
			return fmt.Errorf("%s must not be negative, got %d", key.name, *key.value)
		}
		if *key.value == 0 {
			*key.value = key.def
		}
		if *key.value < key.min || *key.value > key.max {
			return fmt.Errorf("%s must be between %d and %d, got %d", key.name, key.min, key.max, *key.value)
		}
	}
	return nil
}
