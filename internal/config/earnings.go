package config

// PaymentConfig controls compatibility for incoming payments.
type PaymentConfig struct {
	LegacyFixedPayee bool `toml:"legacy_fixed_payee"`
}

// WalletConfig controls the node's isolated wallet pots and the wallet
// reconciler (wallet_reconcile.go).
type WalletConfig struct {
	BondSats int `toml:"bond_sats"`

	NodePostAlarmBlocks uint32 `toml:"node_post_alarm_blocks"`

	Reconcile              bool `toml:"reconcile"`
	ReconcileMinAgeSecs    int  `toml:"reconcile_min_age_secs"`
	ReconcileConflictDepth int  `toml:"reconcile_conflict_depth"`
	ReconcileBatch         int  `toml:"reconcile_batch"`
	ReconcileLookups       int  `toml:"reconcile_lookups"`
	ReconcileVerdicts      int  `toml:"reconcile_verdicts"`
	ReconcileWorkers       int  `toml:"reconcile_workers"`
	ReconcileIntervalSecs  int  `toml:"reconcile_interval_secs"`
}

// BondConfig publishes this node's requested proof-of-funds amount.
type BondConfig struct {
	MinSats int `toml:"min_sats"`
}
