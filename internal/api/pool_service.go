package api

import (
	"github.com/BSVanon/Anvil/internal/counters"
)

// Claim pools (internal/capbox, pool*.go): an owner publishes opaque items
// and others claim them. The store is the capability box store, so the pool
// routes are on and off with [capbox] enabled.
//
// Routes:
//
//	POST /pool/{id}/claim   public; X-Anvil-Capability optional (pool_claim.go)
//	POST /pools/*           owner routes over BRC-31 (pool_owner.go)
//
// Counters carry totals only, never a pool, owner or client.
var (
	poolItemsPublished = counters.Register(counters.Spec{
		Name: "pool_items_published", Public: true,
		Help: "claim pool items published by owners",
	})
	poolSingleUseClaims = counters.Register(counters.Spec{
		Name: "pool_single_use_claims", Public: true,
		Help: "claim pool single-use items served",
	})
	poolFallbackClaims = counters.Register(counters.Spec{
		Name: "pool_fallback_claims", Public: true,
		Help: "claim pool fallback items served",
	})
	poolClaimsRefused = counters.Register(counters.Spec{
		Name: "pool_claims_refused",
		Help: "claim pool claims refused for any reason (operator only)",
	})
)

func init() {
	RegisterService(ServiceDef{
		Name: "claim_pools", Key: "capbox.enabled", Public: true,
		Summary: "claim pools: POST /pool/{id}/claim, single-use items for queue capability holders, a reusable fallback for everyone else",
		On:      func(e *FeatureEnv) bool { return e.Srv.queueStore() != nil },
		Detail: func(e *FeatureEnv) map[string]any {
			detail := map[string]any{"access": "POST /pool/{id}/claim"}
			if store := e.Srv.queueStore(); store != nil {
				o := store.Options()
				detail["max_item_bytes"] = o.PoolMaxItemBytes
				detail["max_items_per_pool"] = o.PoolMaxItems
				detail["claims_per_minute_per_pool"] = o.PoolClaimsPerMinute
				detail["claims_per_minute_per_client"] = o.PoolClaimsPerIPPerMinute
			}
			if e.Srv.messageboxBRC31 {
				detail["owner_routes"] = "brc31"
			}
			return detail
		},
	})
}
