package config

import (
	"fmt"
	"time"
)

const (
	GASPPeersMesh = "mesh"
	GASPPeersSHIP = "ship"
)

// BroadcastConfig controls the bounded network time spent walking broadcast
// destinations. All values apply when the process next starts.
type BroadcastConfig struct {
	RequestTimeout string `toml:"request_timeout"`
	WalkTimeout    string `toml:"walk_timeout"`
	Cooldown       string `toml:"cooldown"`
}

func (c BroadcastConfig) RequestTimeoutDuration() time.Duration {
	return durationValue(c.RequestTimeout)
}
func (c BroadcastConfig) WalkTimeoutDuration() time.Duration { return durationValue(c.WalkTimeout) }
func (c BroadcastConfig) CooldownDuration() time.Duration    { return durationValue(c.Cooldown) }

// ContentSourceConfig is a per-provider request policy. Keys are provider
// names in [content_sources], matching [providers].order.
type ContentSourceConfig struct {
	RatePerSec     float64 `toml:"rate_per_sec"`
	Burst          int     `toml:"burst"`
	RequestTimeout string  `toml:"request_timeout"`
	CooldownMin    string  `toml:"cooldown_min"`
	CooldownMax    string  `toml:"cooldown_max"`
}

// ContentSourcesConfig names the fixed source implementations. Keeping this
// as a table (rather than an arbitrary map) makes each nested key available to
// every settings surface.
type ContentSourcesConfig struct {
	WhatsOnChain ContentSourceConfig `toml:"whatsonchain"`
	BananaBlocks ContentSourceConfig `toml:"bananablocks"`
	Bitails      ContentSourceConfig `toml:"bitails"`
}

func (c ContentSourceConfig) RequestTimeoutDuration() time.Duration {
	return durationValue(c.RequestTimeout)
}
func (c ContentSourceConfig) CooldownMinDuration() time.Duration { return durationValue(c.CooldownMin) }
func (c ContentSourceConfig) CooldownMaxDuration() time.Duration { return durationValue(c.CooldownMax) }

func durationValue(raw string) time.Duration {
	d, _ := time.ParseDuration(raw)
	return d
}

func validateDuration(key, raw string, min, max time.Duration) error {
	d, err := time.ParseDuration(raw)
	if err != nil || d < min || d > max {
		return fmt.Errorf("%s must be between %s and %s", key, min, max)
	}
	return nil
}

func validateInt(key string, value, min, max int) error {
	if value < min || value > max {
		return fmt.Errorf("%s must be between %d and %d", key, min, max)
	}
	return nil
}

func validateFloat(key string, value, min, max float64) error {
	if value < min || value > max {
		return fmt.Errorf("%s must be between %g and %g", key, min, max)
	}
	return nil
}

// The advertiser doubles this interval in its mint gates, so a huge value
// overflows a time.Duration. Seven days is far below that. A value the
// earlier releases loaded is never refused: it is clamped, with one fixed
// warning, so a node can always boot and its settings overlay is never dropped.
const (
	maxAdvertiseIntervalSecs     = 7 * 24 * 3600
	defaultAdvertiseIntervalSecs = 1800
	// AdvertiseIntervalClampedWarning and AdvertiseIntervalResetWarning are
	// the fixed advisories. They carry no value.
	AdvertiseIntervalClampedWarning = "config: overlay.advertise_interval_secs is above 604800 (7 days); using 604800"
	AdvertiseIntervalResetWarning   = "config: overlay.advertise_interval_secs is negative; using the default 1800"
)

func clampAdvertiseInterval(cfg *Config) {
	switch secs := cfg.Overlay.AdvertiseIntervalSecs; {
	case secs < 0:
		cfg.Overlay.AdvertiseIntervalSecs = defaultAdvertiseIntervalSecs
		cfg.addWarning(AdvertiseIntervalResetWarning)
	case secs > maxAdvertiseIntervalSecs:
		cfg.Overlay.AdvertiseIntervalSecs = maxAdvertiseIntervalSecs
		cfg.addWarning(AdvertiseIntervalClampedWarning)
	}
}

func finalizeOperational(cfg *Config) error {
	switch cfg.Overlay.GASPPeers {
	case GASPPeersMesh, GASPPeersSHIP:
	default:
		return fmt.Errorf("overlay.gasp_peers must be %q or %q", GASPPeersMesh, GASPPeersSHIP)
	}
	if err := validateInt64("overlay.topic_max_bytes", cfg.Overlay.TopicMaxBytes, 16<<20, 1<<40); err != nil {
		return err
	}
	if err := validateInt("overlay.topic_quota_warn_percent", cfg.Overlay.TopicQuotaWarnPercent, 50, 99); err != nil {
		return err
	}
	if err := validateInt("overlay.gasp_sync_backoff_max_secs", cfg.Overlay.GASPSyncBackoffMaxSecs, 60, 7*24*3600); err != nil {
		return err
	}
	if err := finalizeSidecar(&cfg.Sidecar); err != nil {
		return err
	}
	clampAdvertiseInterval(cfg)
	if err := validateInt("overlay.gasp_max_graph_nodes", cfg.Overlay.GASPMaxGraphNodes, 16, 4096); err != nil {
		return err
	}
	if err := validateInt("overlay.gasp_max_graph_bytes", cfg.Overlay.GASPMaxGraphBytes, 1<<20, 64<<20); err != nil {
		return err
	}
	if err := validateInt64("overlay.gasp_max_run_bytes", cfg.Overlay.GASPMaxRunBytes, 64<<20, 1<<40); err != nil {
		return err
	}
	if err := validateFloat("overlay.gasp_peer_requests_per_sec", cfg.Overlay.GASPPeerRequestsPerSec, 0, 10000); err != nil {
		return err
	}
	builtin := map[string]bool{"tm_uhrp": true, "tm_users": true, "tm_identity": true, "tm_kvstore": true, "tm_messagebox": true}
	seenBuiltin := make(map[string]bool, len(cfg.Overlay.BuiltinTopics))
	for _, name := range cfg.Overlay.BuiltinTopics {
		if !builtin[name] || seenBuiltin[name] {
			return fmt.Errorf("overlay.builtin_topics contains invalid name %q", name)
		}
		seenBuiltin[name] = true
	}
	b := cfg.BSV
	for _, item := range []struct {
		key, raw string
		min, max time.Duration
	}{
		{"bsv.dial_timeout", b.DialTimeout, time.Second, time.Minute},
		{"bsv.read_timeout", b.ReadTimeout, 5 * time.Second, 10 * time.Minute},
		{"bsv.large_tx_read_timeout", b.LargeTxReadTimeout, 10 * time.Second, 30 * time.Minute},
		{"bsv.write_timeout", b.WriteTimeout, time.Second, 2 * time.Minute},
		{"bsv.header_peer_timeout", b.HeaderPeerTimeout, time.Second, 2 * time.Minute},
	} {
		if err := validateDuration(item.key, item.raw, item.min, item.max); err != nil {
			return err
		}
	}
	if !b.DefaultSeeds && len(b.Nodes) == 0 {
		return fmt.Errorf("bsv.default_seeds=false requires at least one bsv.nodes entry")
	}

	g := cfg.Gateway
	for _, item := range []struct {
		key             string
		value, min, max float64
	}{
		{"gateway.txt_rate_per_sec", g.TXTRatePerSec, .1, 1000}, {"gateway.site_rate_per_sec", g.SiteRatePerSec, .1, 10000},
	} {
		if err := validateFloat(item.key, item.value, item.min, item.max); err != nil {
			return err
		}
	}
	for _, item := range []struct {
		key             string
		value, min, max int
	}{
		{"gateway.txt_rate_burst", g.TXTRateBurst, 1, 10000}, {"gateway.site_rate_burst", g.SiteRateBurst, 1, 100000},
		{"gateway.txt_cache_entries", g.TXTCacheEntries, 100, 1000000}, {"gateway.index_max_origins", g.IndexMaxOrigins, 1, 100000},
		{"gateway.index_max_outpoints", g.IndexMaxOutpoints, 1000, 10000000}, {"gateway.registration_per_identity", g.RegistrationPerIdentity, 1, 1000},
		{"gateway.registration_total", g.RegistrationTotal, 1, 1000000}, {"gateway.scope_max_depth", g.ScopeMaxDepth, 1, 16},
		{"gateway.scope_max_outpoints", g.ScopeMaxOutpoints, 100, 200000},
	} {
		if err := validateInt(item.key, item.value, item.min, item.max); err != nil {
			return err
		}
	}
	if g.ScopeMaxBytes < 1048576 || g.ScopeMaxBytes > 1073741824 {
		return fmt.Errorf("gateway.scope_max_bytes must be between 1048576 and 1073741824")
	}
	for _, item := range []struct {
		key, raw string
		min, max time.Duration
	}{
		{"gateway.txt_lookup_timeout", g.TXTLookupTimeout, 500 * time.Millisecond, 30 * time.Second}, {"gateway.txt_negative_ttl", g.TXTNegativeTTL, time.Second, 24 * time.Hour},
		{"gateway.scope_scan_timeout", g.ScopeScanTimeout, 5 * time.Second, 10 * time.Minute}, {"gateway.scope_retry_ttl", g.ScopeRetryTTL, 5 * time.Second, time.Hour},
		{"gateway.index_poll_interval", g.IndexPollInterval, 5 * time.Second, time.Hour},
	} {
		if err := validateDuration(item.key, item.raw, item.min, item.max); err != nil {
			return err
		}
	}

	c := cfg.Content
	for _, item := range []struct {
		key, raw string
		min, max time.Duration
	}{
		{"content.cache_ttl", c.CacheTTL, time.Minute, 720 * time.Hour}, {"content.fetch_timeout", c.FetchTimeout, time.Second, 2 * time.Minute},
		{"content.track_interval", c.TrackInterval, 5 * time.Second, time.Hour}, {"content.track_retry_max", c.TrackRetryMax, time.Minute, 24 * time.Hour},
		{"content.credential_cache_ttl", c.CredentialCacheTTL, time.Minute, 24 * time.Hour},
	} {
		if err := validateDuration(item.key, item.raw, item.min, item.max); err != nil {
			return err
		}
	}
	m := cfg.Mesh
	for _, item := range []struct {
		key, raw string
		min, max time.Duration
	}{{"mesh.bond_cache_ttl", m.BondCacheTTL, time.Minute, 24 * time.Hour}, {"mesh.bond_request_timeout", m.BondRequestTimeout, time.Second, time.Minute}} {
		if err := validateDuration(item.key, item.raw, item.min, item.max); err != nil {
			return err
		}
	}
	s := cfg.Spent
	for _, item := range []struct {
		key, raw string
		min, max time.Duration
	}{{"spent.request_gap", s.RequestGap, 100 * time.Millisecond, time.Minute}, {"spent.backoff_max", s.BackoffMax, 5 * time.Second, time.Hour}, {"spent.request_timeout", s.RequestTimeout, time.Second, 2 * time.Minute}, {"spent.unconfirmed_ttl", s.UnconfirmedTTL, 5 * time.Second, time.Hour}} {
		if err := validateDuration(item.key, item.raw, item.min, item.max); err != nil {
			return err
		}
	}
	broadcast := cfg.Broadcast
	if err := validateDuration("broadcast.request_timeout", broadcast.RequestTimeout, time.Second, 5*time.Minute); err != nil {
		return err
	}
	if err := validateDuration("broadcast.walk_timeout", broadcast.WalkTimeout, 5*time.Second, 10*time.Minute); err != nil {
		return err
	}
	if broadcast.WalkTimeoutDuration() < broadcast.RequestTimeoutDuration() {
		return fmt.Errorf("broadcast.walk_timeout must be at least broadcast.request_timeout")
	}
	if err := validateDuration("broadcast.cooldown", broadcast.Cooldown, 0, time.Hour); err != nil {
		return err
	}
	for _, item := range []struct {
		key, raw string
		min, max time.Duration
	}{{"api.sse_heartbeat", cfg.API.SSEHeartbeat, 5 * time.Second, 5 * time.Minute}, {"api.proof_refresh_interval", cfg.API.ProofRefreshInterval, 10 * time.Second, time.Hour}} {
		if err := validateDuration(item.key, item.raw, item.min, item.max); err != nil {
			return err
		}
	}
	for name, source := range map[string]ContentSourceConfig{
		"whatsonchain": cfg.ContentSources.WhatsOnChain,
		"bananablocks": cfg.ContentSources.BananaBlocks,
		"bitails":      cfg.ContentSources.Bitails,
	} {
		prefix := "content_sources." + name + "."
		if err := validateFloat(prefix+"rate_per_sec", source.RatePerSec, .1, 1000); err != nil {
			return err
		}
		if err := validateInt(prefix+"burst", source.Burst, 1, 10000); err != nil {
			return err
		}
		if err := validateDuration(prefix+"request_timeout", source.RequestTimeout, time.Second, 2*time.Minute); err != nil {
			return err
		}
		if err := validateDuration(prefix+"cooldown_min", source.CooldownMin, time.Second, time.Hour); err != nil {
			return err
		}
		if err := validateDuration(prefix+"cooldown_max", source.CooldownMax, source.CooldownMinDuration(), 24*time.Hour); err != nil {
			return err
		}
	}
	return nil
}

func validateInt64(key string, value, min, max int64) error {
	if value < min || value > max {
		return fmt.Errorf("%s must be between %d and %d", key, min, max)
	}
	return nil
}
