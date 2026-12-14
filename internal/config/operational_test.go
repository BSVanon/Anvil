package config

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestOperationalDefaultsAndBounds(t *testing.T) {
	cfg, err := Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	got := []string{cfg.BSV.DialTimeout, cfg.BSV.ReadTimeout, cfg.BSV.LargeTxReadTimeout, cfg.BSV.WriteTimeout, cfg.BSV.HeaderPeerTimeout, cfg.Gateway.TXTLookupTimeout, cfg.Gateway.TXTNegativeTTL, cfg.Gateway.ScopeScanTimeout, cfg.Gateway.ScopeRetryTTL, cfg.Gateway.IndexPollInterval, cfg.Content.CacheTTL, cfg.Content.FetchTimeout, cfg.Content.TrackInterval, cfg.Content.TrackRetryMax, cfg.Content.CredentialCacheTTL, cfg.Mesh.BondCacheTTL, cfg.Mesh.BondRequestTimeout, cfg.Spent.RequestGap, cfg.Spent.BackoffMax, cfg.Spent.RequestTimeout, cfg.Spent.UnconfirmedTTL, cfg.Broadcast.RequestTimeout, cfg.Broadcast.WalkTimeout, cfg.Broadcast.Cooldown, cfg.API.SSEHeartbeat, cfg.API.ProofRefreshInterval}
	want := []string{"10s", "30s", "120s", "10s", "15s", "3s", "1m", "2m", "1m", "30s", "24h", "15s", "30s", "30m", "10m", "1h", "10s", "1s", "5m", "15s", "60s", "30s", "60s", "60s", "25s", "1m"}
	if strings.Join(got, ",") != strings.Join(want, ",") || !cfg.BSV.DefaultSeeds || cfg.Gateway.TXTRatePerSec != 5 || cfg.Gateway.TXTRateBurst != 20 || cfg.Gateway.SiteRatePerSec != 50 || cfg.Gateway.SiteRateBurst != 200 || cfg.Gateway.TXTCacheEntries != 10000 || cfg.Gateway.ScopeMaxDepth != 4 || cfg.Gateway.ScopeMaxOutpoints != 2000 || cfg.Gateway.ScopeMaxBytes != 33554432 || cfg.Gateway.IndexMaxOrigins != 1000 || cfg.Gateway.IndexMaxOutpoints != 200000 || cfg.Gateway.RegistrationPerIdentity != 10 || cfg.Gateway.RegistrationTotal != 1000 {
		t.Fatalf("operational defaults differ from the release table")
	}
	if strings.Join(cfg.BSV.Nodes, ",") != strings.Join(defaultBSVSeeds, ",") {
		t.Fatalf("default seeds = %#v, want %#v", cfg.BSV.Nodes, defaultBSVSeeds)
	}
	for name, source := range map[string]ContentSourceConfig{"whatsonchain": cfg.ContentSources.WhatsOnChain, "bananablocks": cfg.ContentSources.BananaBlocks, "bitails": cfg.ContentSources.Bitails} {
		if source.RequestTimeout != "20s" || source.CooldownMin != "1m" || source.CooldownMax != "1h" {
			t.Fatalf("%s default policy = %#v", name, source)
		}
	}
	if cfg.ContentSources.WhatsOnChain.RatePerSec != 3 || cfg.ContentSources.WhatsOnChain.Burst != 1 || cfg.ContentSources.BananaBlocks.RatePerSec != 4 || cfg.ContentSources.BananaBlocks.Burst != 1 || cfg.ContentSources.Bitails.RatePerSec != 10 || cfg.ContentSources.Bitails.Burst != 1 {
		t.Fatal("source rate defaults differ from the release table")
	}
	for _, tc := range []struct{ toml, key string }{
		{"[bsv]\ndial_timeout=\"999ms\"", "bsv.dial_timeout"},
		{"[gateway]\ntxt_rate_per_sec=0.09", "gateway.txt_rate_per_sec"},
		{"[content]\ncache_ttl=\"59s\"", "content.cache_ttl"},
		{"[broadcast]\nwalk_timeout=\"20s\"", "broadcast.walk_timeout"},
	} {
		if _, err := Parse([]byte(tc.toml)); err == nil || !strings.Contains(err.Error(), tc.key) {
			t.Fatalf("%s bound error = %v", tc.key, err)
		}
	}
}

// TestOperationalBoundsLoadThroughParse protects the TOML names as well as
// the validator ranges: every endpoint is decoded through Parse.
func TestOperationalBoundsLoadThroughParse(t *testing.T) {
	type durationCase struct {
		key, section, field, prefix string
		min, max                    time.Duration
	}
	durations := []durationCase{
		{"bsv.dial_timeout", "bsv", "dial_timeout", "", time.Second, time.Minute}, {"bsv.read_timeout", "bsv", "read_timeout", "", 5 * time.Second, 10 * time.Minute}, {"bsv.large_tx_read_timeout", "bsv", "large_tx_read_timeout", "", 10 * time.Second, 30 * time.Minute}, {"bsv.write_timeout", "bsv", "write_timeout", "", time.Second, 2 * time.Minute}, {"bsv.header_peer_timeout", "bsv", "header_peer_timeout", "", time.Second, 2 * time.Minute},
		{"gateway.txt_lookup_timeout", "gateway", "txt_lookup_timeout", "", 500 * time.Millisecond, 30 * time.Second}, {"gateway.txt_negative_ttl", "gateway", "txt_negative_ttl", "", time.Second, 24 * time.Hour}, {"gateway.scope_scan_timeout", "gateway", "scope_scan_timeout", "", 5 * time.Second, 10 * time.Minute}, {"gateway.scope_retry_ttl", "gateway", "scope_retry_ttl", "", 5 * time.Second, time.Hour}, {"gateway.index_poll_interval", "gateway", "index_poll_interval", "", 5 * time.Second, time.Hour},
		{"content.cache_ttl", "content", "cache_ttl", "", time.Minute, 720 * time.Hour}, {"content.fetch_timeout", "content", "fetch_timeout", "", time.Second, 2 * time.Minute}, {"content.track_interval", "content", "track_interval", "", 5 * time.Second, time.Hour}, {"content.track_retry_max", "content", "track_retry_max", "", time.Minute, 24 * time.Hour}, {"content.credential_cache_ttl", "content", "credential_cache_ttl", "", time.Minute, 24 * time.Hour},
		{"mesh.bond_cache_ttl", "mesh", "bond_cache_ttl", "", time.Minute, 24 * time.Hour}, {"mesh.bond_request_timeout", "mesh", "bond_request_timeout", "", time.Second, time.Minute}, {"spent.request_gap", "spent", "request_gap", "", 100 * time.Millisecond, time.Minute}, {"spent.backoff_max", "spent", "backoff_max", "", 5 * time.Second, time.Hour}, {"spent.request_timeout", "spent", "request_timeout", "", time.Second, 2 * time.Minute}, {"spent.unconfirmed_ttl", "spent", "unconfirmed_ttl", "", 5 * time.Second, time.Hour},
		{"broadcast.request_timeout", "broadcast", "request_timeout", "walk_timeout = \"10m\"\n", time.Second, 5 * time.Minute}, {"broadcast.walk_timeout", "broadcast", "walk_timeout", "request_timeout = \"1s\"\n", 5 * time.Second, 10 * time.Minute}, {"broadcast.cooldown", "broadcast", "cooldown", "", 0, time.Hour}, {"api.sse_heartbeat", "api", "sse_heartbeat", "", 5 * time.Second, 5 * time.Minute}, {"api.proof_refresh_interval", "api", "proof_refresh_interval", "", 10 * time.Second, time.Hour},
	}
	for _, source := range []string{"whatsonchain", "bananablocks", "bitails"} {
		section := "content_sources." + source
		durations = append(durations, durationCase{"content_sources." + source + ".request_timeout", section, "request_timeout", "", time.Second, 2 * time.Minute}, durationCase{"content_sources." + source + ".cooldown_min", section, "cooldown_min", "", time.Second, time.Hour}, durationCase{"content_sources." + source + ".cooldown_max", section, "cooldown_max", "cooldown_min = \"1s\"\n", time.Second, 24 * time.Hour})
	}
	for _, tc := range durations {
		t.Run(tc.key, func(t *testing.T) {
			parse := func(v time.Duration) error {
				_, err := Parse([]byte(fmt.Sprintf("[%s]\n%s%s = %q\n", tc.section, tc.prefix, tc.field, v.String())))
				return err
			}
			for _, v := range []struct {
				value time.Duration
				valid bool
			}{{tc.min - time.Nanosecond, false}, {tc.min, true}, {tc.max, true}, {tc.max + time.Nanosecond, false}} {
				err := parse(v.value)
				if v.valid && err != nil || !v.valid && (err == nil || !strings.Contains(err.Error(), tc.key)) {
					t.Fatalf("%s=%s: %v", tc.key, v.value, err)
				}
			}
		})
	}
	type numberCase struct{ key, section, field, min, max string }
	numbers := []numberCase{{"gateway.txt_rate_per_sec", "gateway", "txt_rate_per_sec", "0.1", "1000"}, {"gateway.site_rate_per_sec", "gateway", "site_rate_per_sec", "0.1", "10000"}, {"gateway.txt_rate_burst", "gateway", "txt_rate_burst", "1", "10000"}, {"gateway.site_rate_burst", "gateway", "site_rate_burst", "1", "100000"}, {"gateway.txt_cache_entries", "gateway", "txt_cache_entries", "100", "1000000"}, {"gateway.scope_max_depth", "gateway", "scope_max_depth", "1", "16"}, {"gateway.scope_max_outpoints", "gateway", "scope_max_outpoints", "100", "200000"}, {"gateway.scope_max_bytes", "gateway", "scope_max_bytes", "1048576", "1073741824"}, {"gateway.index_max_origins", "gateway", "index_max_origins", "1", "100000"}, {"gateway.index_max_outpoints", "gateway", "index_max_outpoints", "1000", "10000000"}, {"gateway.registration_per_identity", "gateway", "registration_per_identity", "1", "1000"}, {"gateway.registration_total", "gateway", "registration_total", "1", "1000000"}}
	for _, source := range []string{"whatsonchain", "bananablocks", "bitails"} {
		numbers = append(numbers, numberCase{"content_sources." + source + ".rate_per_sec", "content_sources." + source, "rate_per_sec", "0.1", "1000"}, numberCase{"content_sources." + source + ".burst", "content_sources." + source, "burst", "1", "10000"})
	}
	for _, tc := range numbers {
		t.Run(tc.key, func(t *testing.T) {
			for _, item := range []struct {
				value string
				valid bool
			}{{"0", false}, {tc.min, true}, {tc.max, true}, {tc.max + "1", false}} {
				if tc.min == "0.1" && item.value == "0" {
					item.value = "0.09"
				}
				_, err := Parse([]byte(fmt.Sprintf("[%s]\n%s = %s\n", tc.section, tc.field, item.value)))
				if item.valid && err != nil || !item.valid && (err == nil || !strings.Contains(err.Error(), tc.key)) {
					t.Fatalf("%s=%s: %v", tc.key, item.value, err)
				}
			}
		})
	}
}

// TestOperationalBoundsTable keeps the release table's inclusive bounds in one
// place. Parse invokes the same validators after TOML decode; testing the
// validators directly lets every table row exercise min, max, and both sides
// without duplicating a large TOML fixture for each scalar type.
func TestOperationalBoundsTable(t *testing.T) {
	durations := []struct {
		key      string
		min, max time.Duration
	}{
		{"bsv.dial_timeout", time.Second, time.Minute}, {"bsv.read_timeout", 5 * time.Second, 10 * time.Minute}, {"bsv.large_tx_read_timeout", 10 * time.Second, 30 * time.Minute}, {"bsv.write_timeout", time.Second, 2 * time.Minute}, {"bsv.header_peer_timeout", time.Second, 2 * time.Minute},
		{"gateway.txt_lookup_timeout", 500 * time.Millisecond, 30 * time.Second}, {"gateway.txt_negative_ttl", time.Second, 24 * time.Hour}, {"gateway.scope_scan_timeout", 5 * time.Second, 10 * time.Minute}, {"gateway.scope_retry_ttl", 5 * time.Second, time.Hour}, {"gateway.index_poll_interval", 5 * time.Second, time.Hour},
		{"content.cache_ttl", time.Minute, 720 * time.Hour}, {"content.fetch_timeout", time.Second, 2 * time.Minute}, {"content.track_interval", 5 * time.Second, time.Hour}, {"content.track_retry_max", time.Minute, 24 * time.Hour}, {"content.credential_cache_ttl", time.Minute, 24 * time.Hour},
		{"mesh.bond_cache_ttl", time.Minute, 24 * time.Hour}, {"mesh.bond_request_timeout", time.Second, time.Minute}, {"spent.request_gap", 100 * time.Millisecond, time.Minute}, {"spent.backoff_max", 5 * time.Second, time.Hour}, {"spent.request_timeout", time.Second, 2 * time.Minute}, {"spent.unconfirmed_ttl", 5 * time.Second, time.Hour},
		{"broadcast.request_timeout", time.Second, 5 * time.Minute}, {"broadcast.walk_timeout", 5 * time.Second, 10 * time.Minute}, {"broadcast.cooldown", 0, time.Hour}, {"api.sse_heartbeat", 5 * time.Second, 5 * time.Minute}, {"api.proof_refresh_interval", 10 * time.Second, time.Hour},
		{"content_sources.rate_per_sec.request_timeout", time.Second, 2 * time.Minute}, {"content_sources.cooldown_min", time.Second, time.Hour}, {"content_sources.cooldown_max", time.Second, 24 * time.Hour},
	}
	for _, tc := range durations {
		t.Run(tc.key, func(t *testing.T) {
			if validateDuration(tc.key, tc.min.String(), tc.min, tc.max) != nil || validateDuration(tc.key, tc.max.String(), tc.min, tc.max) != nil {
				t.Fatal("inclusive bound refused")
			}
			if tc.min > 0 && validateDuration(tc.key, (tc.min-time.Nanosecond).String(), tc.min, tc.max) == nil {
				t.Fatal("min-epsilon accepted")
			}
			if validateDuration(tc.key, (tc.max+time.Nanosecond).String(), tc.min, tc.max) == nil {
				t.Fatal("max-epsilon accepted")
			}
		})
	}
	ints := []struct {
		key      string
		min, max int
	}{{"gateway.txt_rate_burst", 1, 10000}, {"gateway.site_rate_burst", 1, 100000}, {"gateway.txt_cache_entries", 100, 1000000}, {"gateway.scope_max_depth", 1, 16}, {"gateway.scope_max_outpoints", 100, 200000}, {"gateway.scope_max_bytes", 1048576, 1073741824}, {"gateway.index_max_origins", 1, 100000}, {"gateway.index_max_outpoints", 1000, 10000000}, {"gateway.registration_per_identity", 1, 1000}, {"gateway.registration_total", 1, 1000000}, {"content_sources.burst", 1, 10000}}
	for _, tc := range ints {
		t.Run(tc.key, func(t *testing.T) {
			if validateInt(tc.key, tc.min, tc.min, tc.max) != nil || validateInt(tc.key, tc.max, tc.min, tc.max) != nil || validateInt(tc.key, tc.min-1, tc.min, tc.max) == nil || validateInt(tc.key, tc.max+1, tc.min, tc.max) == nil {
				t.Fatal("integer bound failure")
			}
		})
	}
	floats := []struct {
		key      string
		min, max float64
	}{{"gateway.txt_rate_per_sec", .1, 1000}, {"gateway.site_rate_per_sec", .1, 10000}, {"content_sources.rate_per_sec", .1, 1000}}
	for _, tc := range floats {
		t.Run(tc.key, func(t *testing.T) {
			if validateFloat(tc.key, tc.min, tc.min, tc.max) != nil || validateFloat(tc.key, tc.max, tc.min, tc.max) != nil || validateFloat(tc.key, tc.min-.01, tc.min, tc.max) == nil || validateFloat(tc.key, tc.max+.01, tc.min, tc.max) == nil {
				t.Fatal("float bound failure")
			}
		})
	}
}

func TestDefaultSeedsCanBeDisabledOnlyWithNodes(t *testing.T) {
	if _, err := Parse([]byte("[bsv]\ndefault_seeds=false\nnodes=[]")); err == nil || err.Error() != "bsv.default_seeds=false requires at least one bsv.nodes entry" {
		t.Fatalf("empty nodes error = %v", err)
	}
	cfg, err := Parse([]byte("[bsv]\ndefault_seeds=false\nnodes=[\"127.0.0.1:8333\"]"))
	if err != nil || len(cfg.BSV.Nodes) != 1 || cfg.BSV.Nodes[0] != "127.0.0.1:8333" {
		t.Fatalf("explicit-only nodes = %#v, %v", cfg.BSV.Nodes, err)
	}
}
