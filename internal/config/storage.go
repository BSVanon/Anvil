package config

import "fmt"

// StorageConfig is the [storage] table: the node rents out disk to hold
// files for admitted callers, each kept until its retention ends.
// Files live under <data_dir>/storage and nothing about them crosses the
// mesh.
type StorageConfig struct {
	// Enabled serves the storage routes (/quote, /find, /list, /cdn/{id}).
	// Default false. Off, they answer ERR_STORAGE_DISABLED.
	Enabled bool `toml:"enabled"`
	// Draining refuses new files and renewals while continuing to serve files
	// already paid for. It applies without a restart.
	Draining bool `toml:"draining"`
	// Allow admits "open" (any authenticated identity, the default),
	// "operator" (operator only), or "listed" (operator and AllowedIdentities).
	Allow string `toml:"allow"`
	// AllowedIdentities holds the compressed public keys in hex for "listed".
	AllowedIdentities []string `toml:"allowed_identities"`
	// MaxBytes caps the bytes stored files and open reservations hold
	// together. Required (above 0) when storage is enabled. Lowering it
	// refuses new uploads and never deletes a file before it expires.
	MaxBytes int64 `toml:"max_bytes"`
	// MinFreeBytes is the floor: free bytes the data dir's disk must keep.
	// At or under it uploads are refused whatever MaxBytes says. Default
	// 5 GiB.
	MinFreeBytes int64 `toml:"min_free_bytes"`
	// MaxObjectBytes bounds one file. Default 1 GiB.
	MaxObjectBytes int64 `toml:"max_object_bytes"`
	// MinRetentionMinutes and MaxRetentionMinutes bound the retention an
	// upload may ask for. Defaults 60 and 525600 (one year).
	MinRetentionMinutes int64 `toml:"min_retention_minutes"`
	MaxRetentionMinutes int64 `toml:"max_retention_minutes"`
	// UploadWindowMinutes is how long an issued /put URL keeps its space
	// reservation. Reservations are memory-only and never survive restart.
	UploadWindowMinutes int64 `toml:"upload_window_minutes"`
	// PricePerGBMonthSats prices customer uploads and renewals: satoshis per
	// gigabyte (10^9 bytes) per 30-day month, rounded up, and never under the
	// advert's mining fee plus its 1-satoshi output. /quote answers it.
	// Default 100000, the reference storage server's 0.03 USD at its
	// 30 USD/BSV fallback rate. 0 is the operator's explicit subsidy: uploads
	// and renewals are free to admitted callers and the node pays
	// each advert. The operator is never charged.
	PricePerGBMonthSats int64 `toml:"price_per_gb_month_sats"`
}

// Storage bounds. maxStorageBytes is 1 PiB, far above any single disk, so
// the cap is bounded only by the install-time disk check.
const (
	maxStorageBytes            = int64(1) << 50
	maxStorageRetentionMinutes = int64(10 * 365 * 24 * 60)
	// maxStoragePriceSats is every satoshi there will be (21M BSV).
	maxStoragePriceSats = int64(2_100_000_000_000_000)
)

func defaultStorageConfig() StorageConfig {
	return StorageConfig{
		MinFreeBytes: 5 << 30, MaxObjectBytes: 1 << 30,
		MinRetentionMinutes: 60, MaxRetentionMinutes: 525600, UploadWindowMinutes: 60,
		PricePerGBMonthSats: 100000, Allow: AllowOpen,
	}
}

func finalizeStorage(c *StorageConfig) error {
	if err := finalizeIdentityAccess("storage", AllowOpen, &c.Allow, &c.AllowedIdentities); err != nil {
		return err
	}
	checks := []struct {
		key      string
		value    int64
		min, max int64
	}{
		{"max_bytes", c.MaxBytes, 0, maxStorageBytes},
		{"min_free_bytes", c.MinFreeBytes, 0, maxStorageBytes},
		{"max_object_bytes", c.MaxObjectBytes, 1, maxStorageBytes},
		{"min_retention_minutes", c.MinRetentionMinutes, 1, maxStorageRetentionMinutes},
		{"max_retention_minutes", c.MaxRetentionMinutes, 1, maxStorageRetentionMinutes},
		{"upload_window_minutes", c.UploadWindowMinutes, 1, maxStorageRetentionMinutes},
		{"price_per_gb_month_sats", c.PricePerGBMonthSats, 0, maxStoragePriceSats},
	}
	for _, check := range checks {
		if check.value < check.min || check.value > check.max {
			return fmt.Errorf("storage.%s must be from %d through %d, got %d", check.key, check.min, check.max, check.value)
		}
	}
	if c.MinRetentionMinutes > c.MaxRetentionMinutes {
		return fmt.Errorf("storage.min_retention_minutes must not exceed storage.max_retention_minutes")
	}
	if c.Enabled && c.MaxBytes == 0 {
		return fmt.Errorf("storage.max_bytes must be set when storage.enabled is true")
	}
	return nil
}
