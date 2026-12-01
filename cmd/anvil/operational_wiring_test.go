package main

import (
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
)

// These tests load a non-default TOML value before entering the same
// config-to-options helpers the daemon's wire functions use.
func TestOperationalWireOptionsFromLoadedConfig(t *testing.T) {
	cfg, err := config.Parse([]byte(`
[gateway]
txt_rate_per_sec = 0.2
txt_rate_burst = 2
txt_lookup_timeout = "1s"
txt_negative_ttl = "2s"
txt_cache_entries = 101

[content]
cache_ttl = "2h"
fetch_timeout = "2s"

[spent]
request_gap = "200ms"
backoff_max = "6s"
request_timeout = "2s"
unconfirmed_ttl = "6s"

[mesh]
min_bond_sats = 1
bond_cache_ttl = "2m"
bond_request_timeout = "2s"
`))
	if err != nil {
		t.Fatal(err)
	}

	t.Run("gateway", func(t *testing.T) {
		opts := gatewayResolverOptions(cfg.Gateway, nil)
		if opts.RatePerSec != .2 || opts.RateBurst != 2 || opts.LookupTimeout != time.Second || opts.NegativeTTL != 2*time.Second || opts.CacheEntries != 101 {
			t.Fatalf("resolver options = %+v", opts)
		}
	})
	t.Run("content cache", func(t *testing.T) {
		cacheTTL, fetchTimeout := contentOperationalOptions(cfg.Content)
		if cacheTTL != 2*time.Hour || fetchTimeout != 2*time.Second {
			t.Fatalf("content options = %s, %s", cacheTTL, fetchTimeout)
		}
	})
	t.Run("spent", func(t *testing.T) {
		opts := spentWatchOptions(cfg.Spent, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if opts.RequestGap != 200*time.Millisecond || opts.BackoffMax != 6*time.Second || opts.UnconfirmedTTL != 6*time.Second || opts.HTTPClient.Timeout != 2*time.Second {
			t.Fatalf("spent options = %+v", opts)
		}
		if wiring := newSpentRouteWiring(cfg.Spent, nil, opts.Logger); wiring.checker == nil {
			t.Fatal("spent wire did not build watcher")
		}
	})
	t.Run("bond", func(t *testing.T) {
		opts := configuredBondOptions(cfg.Mesh)
		if opts.cacheTTL != 2*time.Minute || opts.requestTimeout != 2*time.Second {
			t.Fatalf("bond options = %+v", opts)
		}
		if checker := configuredBondChecker(cfg.Mesh); !checker.Required() {
			t.Fatal("mesh wire options did not build required checker")
		}
	})
}
