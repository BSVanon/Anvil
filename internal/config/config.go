package config

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"time"
)

type Config struct {
	Node           NodeConfig           `toml:"node"`
	Identity       IdentityConfig       `toml:"identity"`
	Payment        PaymentConfig        `toml:"payment"`
	Wallet         WalletConfig         `toml:"wallet"`
	Bond           BondConfig           `toml:"bond"`
	Peers          PeersConfig          `toml:"peers"`
	Mesh           MeshConfig           `toml:"mesh"`
	LegacyMesh     DeprecatedMeshConfig `toml:"foundry"` // deprecated seeds-only alias — use [mesh]
	BSV            BSVConfig            `toml:"bsv"`
	ARC            ARCConfig            `toml:"arc"`
	JungleBus      JungleBusConfig      `toml:"junglebus"`
	Overlay        OverlayConfig        `toml:"overlay"`
	Envelopes      EnvelopeConfig       `toml:"envelopes"`
	Messaging      MessagingConfig      `toml:"messaging"`
	Handles        HandlesConfig        `toml:"handles"`
	Mempool        MempoolConfig        `toml:"mempool"`
	API            APIConfig            `toml:"api"`
	Capabilities   CapabilitiesConfig   `toml:"capabilities"`
	Gateway        GatewayConfig        `toml:"gateway"`
	Content        ContentConfig        `toml:"content"`
	CertGate       CertGateConfig       `toml:"certgate"`
	Providers      ProvidersConfig      `toml:"providers"`
	Spent          SpentConfig          `toml:"spent"`
	Broadcast      BroadcastConfig      `toml:"broadcast"`
	ContentSources ContentSourcesConfig `toml:"content_sources"`
	Upgrade        UpgradeConfig        `toml:"upgrade"`
	Log            LogConfig            `toml:"log"`
	GoodNeighbour  GoodNeighbourConfig  `toml:"good_neighbour"`
	Monitor        MonitorConfig        `toml:"monitor"`
	Ops            OpsConfig            `toml:"ops"`
	Sidecar        SidecarConfig        `toml:"sidecar"`
	Stats          StatsConfig          `toml:"stats"`
	Net            NetConfig            `toml:"net"`
	Capbox         CapboxConfig         `toml:"capbox"`
	Relay          RelayConfig          `toml:"relay"`
	OHTTP          OHTTPConfig          `toml:"ohttp"`
	Feeds          FeedsConfig          `toml:"feeds"`
	Push           PushConfig           `toml:"push"`
	Storage        StorageConfig        `toml:"storage"`
	Channels       ChannelsConfig       `toml:"channels"`
	Warnings       []string             `toml:"-"`
}

// addWarning records a configuration advisory once, preserving first-seen
// order so daemon logs and doctor output remain stable.
func (c *Config) addWarning(msg string) {
	for _, warning := range c.Warnings {
		if warning == msg {
			return
		}
	}
	c.Warnings = append(c.Warnings, msg)
}

// CapabilitiesConfig holds custom entries surfaced in /.well-known/anvil.
// The entries let machine consumers discover operator-provided services.
type CapabilitiesConfig struct {
	// Custom is a freeform list of capability entries. Each entry is a
	// map[string]interface{} so operators can include any fields relevant
	// to the capability type without requiring schema changes in Anvil.
	// Recommended fields per capability: "type", "description", "access",
	// "payment". Additional fields pass through as-is.
	Custom []map[string]interface{} `toml:"custom"`
}

type NodeConfig struct {
	Name      string `toml:"name"`
	DataDir   string `toml:"data_dir"`
	Listen    string `toml:"listen"`
	APIListen string `toml:"api_listen"`
	PublicURL string `toml:"public_url"` // public-facing API URL for overlay registration (e.g. "https://node.example.com")
	Contact   string `toml:"contact"`

	// Mode is "standard" (default) or "gateway" — only changes installer
	// defaults (internal/gateway); nothing here branches on it at runtime.
	Mode string `toml:"mode"`

	// SettingsRestartHour is the UTC hour (0-23) at which the node restarts
	// itself to apply saved settings that wait for a restart. Nil (unset) is
	// off; 0 is midnight UTC. See settings_restart_hour.go.
	SettingsRestartHour *int `toml:"settings_restart_hour"`
}

type IdentityConfig struct {
	WIF string `toml:"wif"`
}

type PeersConfig struct {
	Seeds []string `toml:"seeds"`
}

type JungleBusSubscription struct {
	ID        string `toml:"id"`
	Name      string `toml:"name"`
	FromBlock uint32 `toml:"from_block"`
}

type JungleBusConfig struct {
	Enabled       bool                    `toml:"enabled"`
	URL           string                  `toml:"url"`
	Subscriptions []JungleBusSubscription `toml:"subscriptions"`
}

type OverlayConfig struct {
	Enabled bool     `toml:"enabled"`
	Topics  []string `toml:"topics"`
	// PublishTopics limits on-chain SHIP/SLAP advertisements to these hosted
	// manager or lookup-service names. Empty preserves normal advertising.
	PublishTopics []string `toml:"publish_topics"`

	// BuiltinTopics selects the canonical built-ins this node hosts.  The
	// declaration loader still reserves all five names, including omitted ones.
	BuiltinTopics []string `toml:"builtin_topics"`
	// TopicMaxBytes separately caps a declared topic's lookup index and stored
	// output bytes; the latter count stored output scripts and their transaction
	// BEEF, not per-record index overhead.
	TopicMaxBytes int64 `toml:"topic_max_bytes"`
	// TopicQuotaWarnPercent is the stored-bytes usage percentage at which a
	// declared topic becomes an operator warning. It takes effect on restart.
	TopicQuotaWarnPercent int `toml:"topic_quota_warn_percent"`

	// UHRPLegacyAdmit lets a new submission admit a legacy OP_FALSE OP_RETURN
	// "UHRP" advert into tm_uhrp. On by default (v3.10.1 behaviour), and the
	// node sends X-Overlay-Notice: uhrp_legacy_deprecated when one is
	// admitted; the overlay.uhrp_legacy doctor row is always present while the
	// overlay runs and counts them. BRC-26 defines only the signed PushDrop
	// advert and v4 will refuse the legacy form. False refuses it from a
	// current submit (/submit, /overlay/submit, or one a peer forwards) on this
	// node only: GASP still brings in legacy adverts that no submit delivered.
	// Adverts already stored are never removed. It takes effect on restart.
	UHRPLegacyAdmit bool `toml:"uhrp_legacy_admit"`

	// EnableGASPSync controls participation in canonical BRC-88
	// SHIP/SLAP federation. When true (default), the v3 engine
	// advertises this node's hosted topics on-chain via the canonical
	// Advertiser, discovers federation peers via SHIP/SLAP trackers,
	// and runs periodic GASP sync against discovered peers. Operators
	// who want pure single-node operation set this to false. Disabling
	// only suppresses *outbound* federation; inbound GASP routes
	// (/requestSyncResponse, /requestForeignGASPNode) remain served
	// because they expose state we already index locally.
	EnableGASPSync bool `toml:"enable_gasp_sync"`

	// GASPPeers defaults to "mesh", which reads local SHIP records to find mesh peers without an outside lookup.
	GASPPeers string `toml:"gasp_peers"`

	// SHIPTrackers / SLAPTrackers are bootstrap URLs for canonical
	// BRC-88 service discovery. Empty values fall back to go-sdk's
	// DEFAULT_SLAP_TRACKERS (overlay/lookup.DEFAULT_SLAP_TRACKERS),
	// which lists the SDK's public infrastructure. Operators
	// can override to point at their own federation, an internal
	// staging tracker, or a regional preference.
	SHIPTrackers []string `toml:"ship_trackers"`
	SLAPTrackers []string `toml:"slap_trackers"`

	// NamedPeers is a closed-network allowlist of overlay base URLs.
	// Empty means today's behaviour, including the public_url
	// requirement below. Entries are trimmed; blank entries are
	// skipped (cmd/anvil's sanitizeNamedPeers), so a stray blank string
	// doesn't count as "set".
	//
	// When set, GASP sync wiring (lookup federation, SHIP/SLAP
	// resolution, and sync for every topic — not just tm_ship/tm_slap)
	// is wired regardless of [node] public_url, so a node can peer with
	// named nodes and run GASP catch-up with no public_url at all.
	// ship_trackers / slap_trackers and go-sdk's DEFAULT_SLAP_TRACKERS
	// fallback are not consulted in this mode, and the baked-in default
	// header-fallback peer is not appended either (see
	// ensureHeaderFallbackPeers).
	//
	// The SHIP/SLAP Advertiser is NEVER constructed when NamedPeers is
	// set, even if public_url is also set: an advert transaction would
	// still reach the configured Broadcaster/ARC and permanently link
	// this node's identity on-chain — the exact outcome closed-network
	// mode exists to prevent. See cmd/anvil's wireV3Federation.
	NamedPeers []string `toml:"named_peers"`

	// GASPSyncIntervalSecs is how often we pull canonical federation
	// state from discovered peers (every N seconds). v3.0.0-v3.0.6
	// hardcoded this at 300s (5 min), inherited from overlay-express
	// defaults. In production that translates to ~3 Mbps sustained RX
	// on small VPSes because the canonical engine re-requests
	// advertisements with since=0 each cycle (no cursor persistence
	// yet — see v3.0.8 candidate work). v3.0.7 bumps the default to
	// 1800 (30 min) to match SyncAdvertisements + cut bandwidth ~6x.
	// Operators who want faster discovery can dial back down; aim for
	// 60s as a floor or you'll hit upstream tracker rate limits.
	// 0 or unset → default 1800.
	GASPSyncIntervalSecs int `toml:"gasp_sync_interval_secs"`

	// GASPSyncRunTimeoutSecs caps one complete GASP sync run, including all
	// topics, peers and pages. 0 or unset → default 600 seconds. This keeps a
	// peer that continues to make bounded per-page progress from monopolizing
	// the serial sync loop indefinitely.
	GASPSyncRunTimeoutSecs int `toml:"gasp_sync_run_timeout_secs"`

	// GASPSyncBackoffMaxSecs caps how long one (peer, topic) pair whose GASP
	// pull fails, or returns a full page without moving the cursor, is skipped.
	// The skip starts at one sync interval and doubles per failed attempt up to
	// this cap; a pull that makes progress or catches up clears it. A value
	// below the sync interval skips one interval at most. Default 86400.
	GASPSyncBackoffMaxSecs int `toml:"gasp_sync_backoff_max_secs"`

	// GASPMaxGraphNodes caps how many transactions one GASP root's dependency
	// graph may hold. A root that needs more is refused (and skipped) instead of
	// being walked. Default 256, range 16 to 4096.
	GASPMaxGraphNodes int `toml:"gasp_max_graph_nodes"`

	// GASPMaxGraphBytes caps the bytes one GASP root's dependency graph may
	// fetch, and the bytes the finalizing step may rebuild for it. Default
	// 33554432 (32 MiB), range 1048576 to 67108864.
	GASPMaxGraphBytes int `toml:"gasp_max_graph_bytes"`

	// GASPMaxRunBytes caps the node bytes one GASP sync run may fetch, over all
	// its peers, topics and pages. The run ends when it is reached, without
	// backing any peer off, and the next run continues from the saved cursors.
	// Default 1073741824 (1 GiB), range 67108864 (64 MiB) to 1099511627776
	// (1 TiB).
	GASPMaxRunBytes int64 `toml:"gasp_max_run_bytes"`

	// GASPPeerRequestsPerSec limits all outbound GASP requests to one remote
	// authority across topics and sync runs. Default 5; 0 disables the limit.
	GASPPeerRequestsPerSec float64 `toml:"gasp_peer_requests_per_sec"`

	// AdvertiseIntervalSecs is how often the canonical Advertiser
	// reconciles our own SHIP/SLAP outputs against the hosted topic
	// set. Historically hardcoded at 1800s; the field exists for
	// symmetry with GASPSyncIntervalSecs. 0 or unset → default 1800.
	AdvertiseIntervalSecs int `toml:"advertise_interval_secs"`
}

// MempoolConfig controls P2P mempool transaction monitoring.
// When enabled, the node maintains a long-lived connection to a BSV peer
// and selectively indexes transactions matching its coverage filter.
type MempoolConfig struct {
	Enabled    bool  `toml:"enabled"`     // opt-in (default: false)
	Prefixes   []int `toml:"prefixes"`    // explicit coverage bytes (0-255); empty = auto
	MaxTxSize  int   `toml:"max_tx_size"` // skip txs larger than this (bytes, 0 = no limit)
	TTLSeconds int   `toml:"ttl_seconds"` // evict entries older than this
}

type EnvelopeConfig struct {
	MaxEphemeralTTL   int `toml:"max_ephemeral_ttl"`
	MaxDurableSize    int `toml:"max_durable_size"`
	MaxDurableStoreMB int `toml:"max_durable_store_mb"`
	WarnAtPercent     int `toml:"warn_at_percent"`
	// MaxFutureSkewSecs: an envelope dated further than this ahead of the
	// receive time is refused (60..86400, default 600).
	MaxFutureSkewSecs int `toml:"max_future_skew_secs"`
	// MaxTopicBytes: an envelope whose topic is longer than this is refused
	// (16..4096, default 256). Stored envelopes are kept.
	MaxTopicBytes int `toml:"max_topic_bytes"`
}

type APIConfig struct {
	AuthToken              string   `toml:"auth_token"`
	OperatorKeys           []string `toml:"operator_keys"`
	TLSCert                string   `toml:"tls_cert"`
	TLSKey                 string   `toml:"tls_key"`
	RateLimit              int      `toml:"rate_limit"`
	TrustProxy             bool     `toml:"trust_proxy"`
	TrustProxyHops         int      `toml:"trust_proxy_hops"`
	MessageboxRateLimit    int      `toml:"messagebox_rate_limit"`
	MessageboxRateBurst    int      `toml:"messagebox_rate_burst"`
	BRC31CertificateWait   string   `toml:"brc31_certificate_wait"`
	BRC31PendingSessionTTL string   `toml:"brc31_pending_session_ttl"`
	BRC31MaxSessions       int      `toml:"brc31_max_sessions"`
	BRC31MaxPerSource      int      `toml:"brc31_max_sessions_per_source"`
	BRC31MaxPerIdentity    int      `toml:"brc31_max_sessions_per_identity"`
	PaymentSatoshis        int      `toml:"payment_satoshis"` // default per-request price; 0 = free
	// RequireMempool, X402ProofScheme, X402MintBurst, X402MintsPerMinute and
	// NoncePoolSize named the deprecated X402-Proof scheme, removed in
	// v3.7.0. They are still parsed so an old anvil.toml keeps loading, but
	// none of them does anything now. Load itself stays silent: daemon
	// startup warns once per key set to a non-default value, and anvil
	// doctor reports the same keys.
	RequireMempool       bool             `toml:"require_mempool"`
	EndpointPrices       map[string]int   `toml:"endpoint_prices"` // per-endpoint price overrides (path → sats)
	X402ProofScheme      bool             `toml:"x402_proof_scheme"`
	X402MintBurst        int              `toml:"x402_mint_burst"`
	X402MintsPerMinute   int              `toml:"x402_mints_per_minute"`
	AppPayments          AppPaymentConfig `toml:"app_payments"`
	ExplorerOrigin       string           `toml:"explorer_origin"` // fallback content_origin for /explorer (survives catalog expiry)
	ExplorerPublisher    string           `toml:"explorer_publisher"`
	AppPublishers        []string         `toml:"app_publishers"`
	NoncePoolSize        int              `toml:"nonce_pool_size"` // 0 defaults to 100; see the comment above RequireMempool
	SSEHeartbeat         string           `toml:"sse_heartbeat"`
	ProofRefreshInterval string           `toml:"proof_refresh_interval"`
}

func (c APIConfig) SSEHeartbeatDuration() time.Duration { return durationValue(c.SSEHeartbeat) }
func (c APIConfig) ProofRefreshIntervalDuration() time.Duration {
	return durationValue(c.ProofRefreshInterval)
}

// AppPaymentConfig controls which non-custodial payment models apps can use.
// Per NON_CUSTODIAL_PAYMENT_POLICY.md, the defaults are safe: all models
// enabled with a reasonable price cap. Custodial patterns (receive-and-forward,
// hold-on-behalf, revenue-share-via-wallet) are NOT configurable — they are
// hardcoded prohibitions enforced by the absence of any code path that could
// perform them.
type AppPaymentConfig struct {
	AllowPassthrough bool `toml:"allow_passthrough"`  // allow apps to set their own payee scripts (Model 2)
	AllowSplit       bool `toml:"allow_split"`        // allow dual-output node+app payments (Model 3)
	AllowTokenGating bool `toml:"allow_token_gating"` // allow apps to gate via signed credentials (Model 4)
	MaxAppPriceSats  int  `toml:"max_app_price_sats"` // cap on app-declared prices; 0 = no cap
	// TopicRuleSigners pins who may set a /data topic's payment or token rule,
	// as "<topic>=<compressed pubkey hex>" entries; see topic_rules.go.
	TopicRuleSigners []string `toml:"topic_rule_signers"`
}

// AuthTokenForWIF is the operator token a node with this identity derives
// when none is configured.
func AuthTokenForWIF(wif string) string { return deriveAuthToken(wif) }

// deriveAuthToken deterministically derives an API bearer token from a WIF.
// Uses HMAC-SHA256 so the token is stable across restarts.
func deriveAuthToken(wif string) string {
	mac := hmac.New(sha256.New, []byte(wif))
	mac.Write([]byte("anvil-api-auth"))
	return hex.EncodeToString(mac.Sum(nil))
}
