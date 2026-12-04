package config

import (
	"testing"

	"github.com/BSVanon/Anvil/internal/config/settings"
)

func TestCapboxPoolDefaultsAndBounds(t *testing.T) {
	cfg, err := Parse([]byte(""))
	if err != nil {
		t.Fatal(err)
	}
	c := cfg.Capbox
	if c.PoolsPerOwner != 16 || c.PoolMaxItems != 1000 || c.PoolMaxItemBytes != 16384 ||
		c.PoolClaimsPerMinute != 120 || c.PoolClaimsPerIPPerMinute != 30 ||
		c.PoolOwnerMaxBytes != 64<<20 || c.PoolMaxStoreBytes != 1<<30 {
		t.Fatalf("pool defaults = %+v", c)
	}
	cfg, err = Parse([]byte("[capbox]\npool_max_items = 7\npools_per_owner = 2\n"))
	if err != nil || cfg.Capbox.PoolMaxItems != 7 || cfg.Capbox.PoolsPerOwner != 2 || cfg.Capbox.PoolMaxItemBytes != 16384 {
		t.Fatalf("parsed = %+v, %v", cfg.Capbox, err)
	}
	for _, bad := range []string{
		"pools_per_owner = 0", "pools_per_owner = 1001",
		"pool_max_items = 0", "pool_max_items = 100001",
		"pool_max_item_bytes = 0", "pool_max_item_bytes = 1048577",
		"pool_claims_per_minute = 0", "pool_claims_per_minute = 6001",
		"pool_claims_per_ip_per_minute = 0", "pool_claims_per_ip_per_minute = -1",
		"pool_owner_max_bytes = 1048575", "pool_owner_max_bytes = 1099511627777",
		"pool_max_store_bytes = 1048575", "pool_max_store_bytes = 4398046511105",
	} {
		if _, err := Parse([]byte("[capbox]\n" + bad + "\n")); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

// Every pool key is a reflected settings key, so `anvil config set` and
// `anvil config get` handle it like any other key.
func TestCapboxPoolKeysAreSettableKeys(t *testing.T) {
	known := map[string]bool{}
	for _, k := range settings.KnownKeys(Config{}) {
		known[k.Name] = true
	}
	for _, name := range []string{
		"capbox.pools_per_owner", "capbox.pool_max_items", "capbox.pool_max_item_bytes",
		"capbox.pool_claims_per_minute", "capbox.pool_claims_per_ip_per_minute",
		"capbox.pool_owner_max_bytes", "capbox.pool_max_store_bytes",
	} {
		if !known[name] {
			t.Errorf("%s is not a known settings key", name)
		}
	}
}
