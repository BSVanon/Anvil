package config

// PaymentConfig controls compatibility for incoming payments.
type PaymentConfig struct {
	LegacyFixedPayee bool `toml:"legacy_fixed_payee"`
}

// WalletConfig controls the node's isolated wallet pots.
type WalletConfig struct {
	BondSats int `toml:"bond_sats"`
}

// BondConfig publishes this node's requested proof-of-funds amount.
type BondConfig struct {
	MinSats int `toml:"min_sats"`
}
