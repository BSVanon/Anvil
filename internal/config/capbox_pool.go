package config

// The claim pool keys of [capbox]. A pool is a set of opaque items an owner
// publishes and others claim (internal/capbox, pool.go).

func defaultCapboxPool(c *CapboxConfig) {
	c.PoolsPerOwner = 16
	c.PoolMaxItems = 1000
	c.PoolMaxItemBytes = 16 << 10
	c.PoolClaimsPerMinute = 120
	c.PoolClaimsPerIPPerMinute = 30
	c.PoolOwnerMaxBytes = 64 << 20
	c.PoolMaxStoreBytes = 1 << 30
}

type capboxCheck = struct {
	key      string
	value    int64
	min, max int64
}

func capboxPoolChecks(c *CapboxConfig) []capboxCheck {
	return []capboxCheck{
		{"pools_per_owner", int64(c.PoolsPerOwner), 1, 1000},
		{"pool_max_items", int64(c.PoolMaxItems), 1, 100000},
		{"pool_max_item_bytes", int64(c.PoolMaxItemBytes), 1, 1 << 20},
		{"pool_claims_per_minute", int64(c.PoolClaimsPerMinute), 1, 6000},
		{"pool_claims_per_ip_per_minute", int64(c.PoolClaimsPerIPPerMinute), 1, 6000},
		{"pool_owner_max_bytes", c.PoolOwnerMaxBytes, 1 << 20, 1 << 40},
		{"pool_max_store_bytes", c.PoolMaxStoreBytes, 1 << 20, 1 << 42},
	}
}
