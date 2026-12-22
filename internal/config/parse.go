package config

import (
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/BSVanon/Anvil/internal/config/settings"
	"github.com/BurntSushi/toml"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

// Parse decodes configuration bytes, applies defaults, and performs every
// intrinsic validation without consulting files or environment variables.
func Parse(data []byte) (*Config, error) {
	return parse(data, filepath.Join("/etc/anvil", "anvil.toml"), true)
}

func parse(data []byte, configPath string, finalizeARC bool) (*Config, error) {
	cfg := defaultConfig()
	md, err := toml.Decode(string(data), cfg)
	if err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	cfg.Content.cacheMaxBytesSet = md.IsDefined("content", "cache_max_bytes")
	if keys := undecodedContentKeys(md); len(keys) > 0 {
		cfg.addWarning("content: unknown [content] key(s), check for a typo: " + strings.Join(keys, ", "))
	}
	if keys := undecodedChannelKeys(md); len(keys) > 0 {
		return nil, fmt.Errorf("channels: unknown [channels] key(s): %s", strings.Join(keys, ", "))
	}
	if err := finalizeCertGate(data, cfg); err != nil {
		return nil, err
	}
	if err := finalizeSpent(&cfg.Spent); err != nil {
		return nil, err
	}
	if err := finalizeAPI(&cfg.API); err != nil {
		return nil, err
	}
	if err := finalizeLog(&cfg.Log); err != nil {
		return nil, err
	}
	if err := finalizeFeeds(&cfg.Feeds); err != nil {
		return nil, err
	}
	if err := finalizePush(&cfg.Push); err != nil {
		return nil, err
	}
	if err := finalizeStorage(&cfg.Storage); err != nil {
		return nil, err
	}
	if err := finalizeChannels(&cfg.Channels); err != nil {
		return nil, err
	}
	if err := finalizeGoodNeighbour(cfg); err != nil {
		return nil, err
	}
	if err := finalizeWalletReconcile(&cfg.Wallet); err != nil {
		return nil, err
	}
	if err := finalizeCapbox(&cfg.Capbox); err != nil {
		return nil, err
	}
	if err := finalizeRelay(&cfg.Relay); err != nil {
		return nil, err
	}
	if err := finalizeOHTTP(&cfg.OHTTP); err != nil {
		return nil, err
	}
	if err := finalizeOperational(cfg); err != nil {
		return nil, err
	}
	if err := finalizeTopicRules(cfg); err != nil {
		return nil, err
	}
	// Removed-scheme settings are no longer warned about here: every CLI
	// subcommand calls Load, and warning on each of them would print on every
	// one, not just at daemon start. See WarnRemovedProofSchemeSettings
	// (proofoff_warnings.go), which the daemon-start path calls once instead.
	applyScalarDefaults(cfg)
	if err := normalizeOperatorKeys(&cfg.API); err != nil {
		return nil, err
	}
	if err := normalizeMessagingPrivacy(cfg); err != nil {
		return nil, fmt.Errorf("messaging privacy config: %w", err)
	}
	if err := validatePrivateHomeNetwork(&cfg.Messaging, &cfg.Mesh); err != nil {
		return nil, err
	}
	if err := validatePrivateHomeWatchCapacity(&cfg.Messaging, &cfg.CertGate); err != nil {
		return nil, err
	}
	if err := finalizeGateway(cfg, configPath); err != nil {
		return nil, err
	}
	if err := finalizeContent(cfg); err != nil {
		return nil, err
	}
	if cfg.Content.Serve == ContentServeScoped && strings.TrimSpace(cfg.API.ExplorerOrigin) != "" {
		origin, ok := normalizeOutpoint(strings.TrimSpace(cfg.API.ExplorerOrigin))
		if !ok {
			cfg.addWarning(fmt.Sprintf("api: explorer_origin %q is not a valid outpoint; omitted from scoped content", cfg.API.ExplorerOrigin))
		} else {
			cfg.Content.AllowOrigins = append(cfg.Content.AllowOrigins, origin)
		}
	}
	if err := finalizeProviders(&cfg.Providers); err != nil {
		return nil, err
	}
	if err := finalizeUpgrade(&cfg.Upgrade); err != nil {
		return nil, err
	}
	if err := finalizeNet(cfg, md); err != nil {
		return nil, err
	}
	if err := finalizeMeshConfig(&cfg.Mesh, cfg.LegacyMesh); err != nil {
		return nil, err
	}
	cfg.Mesh.recordClosureSource(settings.SourceBase, definedIgnoringCase(md, "mesh", cfg.Mesh.closureKeyLeaf()))
	if finalizeARC {
		if err := finalizeARCBroadcasters(&cfg.ARC, &cfg.Providers); err != nil {
			return nil, err
		}
	}
	// Guarantee the BSV header-sync peer list always carries the canonical
	// fallback seeds. Older `anvil deploy` templates wrote a single peer
	// (seed.bitcoinsv.io:8333); when that seed drops the P2P handshake the syncer
	// has nothing to rotate to and headers go stale. Appending the defaults here
	// repairs those configs at runtime — the fix takes effect on `anvil upgrade`
	// with no config edit required.
	if cfg.BSV.DefaultSeeds {
		cfg.BSV.Nodes = ensureFallbackSeeds(cfg.BSV.Nodes)
	}
	warnInvalidAllowedPeerPoints(cfg)
	// Bake the canonical header-fallback peer into every config (unless the
	// operator disabled it), minus this node's own public URL. This makes the
	// mesh header self-heal automatic on `anvil upgrade` — no per-node config edit
	// — mirroring the default BSV seeds above. Consulted when P2P sync fails or the
	// stored tip is stale. A closed-network node ([overlay] named_peers set) never
	// gets the baked-in default appended here either — only its own explicitly
	// configured header_fallback_peers apply.
	cfg.BSV.HeaderFallbackPeers = ensureHeaderFallbackPeers(cfg.BSV.HeaderFallbackPeers, cfg.Node.PublicURL, cfg.BSV.HeaderFallbackDisabled, len(cfg.Overlay.NamedPeers) > 0)
	return cfg, nil
}

// Load retains the daemon's path-dependent checks, environment overrides, and
// derived authentication token after the byte-only parse.
func Load(path string) (*Config, error) {
	cfg, _, err := LoadWithOverlayReader(path, os.ReadFile)
	return cfg, err
}

// LoadStrictOverlay loads a config for a caller that must not proceed when
// the daemon's settings overlay exists but cannot be read. Invalid overlays
// still follow the daemon behavior: the base config is used with a warning.
func LoadStrictOverlay(path string) (*Config, error) {
	return LoadStrictOverlayWithReader(path, os.ReadFile)
}

// LoadStrictOverlayWithReader is LoadStrictOverlay with an injectable overlay
// reader for callers that need to read the overlay with different privileges.
func LoadStrictOverlayWithReader(path string, readOverlay func(string) ([]byte, error)) (*Config, error) {
	if readOverlay == nil {
		return nil, errors.New("settings overlay reader is missing")
	}
	var unreadable error
	cfg, _, err := LoadWithOverlayReader(path, func(overlayPath string) ([]byte, error) {
		overlay, overlayErr := readOverlay(overlayPath)
		if overlayErr != nil && !os.IsNotExist(overlayErr) {
			unreadable = overlayErr
		}
		return overlay, overlayErr
	})
	if err != nil {
		return nil, err
	}
	if unreadable != nil {
		return nil, fmt.Errorf("read settings overlay: %w", unreadable)
	}
	return cfg, nil
}

// LoadWithOverlayReader retains Load's base-config behavior while allowing a
// privileged caller to supply a safe reader for the daemon-writable overlay.
// overlayValid is false when a present overlay was unreadable or invalid.
func LoadWithOverlayReader(path string, readOverlay func(string) ([]byte, error)) (*Config, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false, fmt.Errorf("read config: %w", err)
	}
	return loadBytesWithOverlayReader(data, path, readOverlay)
}

// LoadBytes applies Load's path-dependent checks to already-read root
// configuration. Callers that must lower privileges before inspecting an
// operator-owned data directory can read the root configuration first.
func LoadBytes(data []byte, path string) (*Config, error) {
	cfg, _, err := loadBytesWithOverlayReader(data, path, os.ReadFile)
	return cfg, err
}

func loadBytesWithOverlayReader(data []byte, path string, readOverlay func(string) ([]byte, error)) (*Config, bool, error) {
	if readOverlay == nil {
		return nil, false, errors.New("settings overlay reader is missing")
	}
	cfg, err := parse(data, path, false)
	if err != nil {
		return nil, false, err
	}
	baseConfig := cfg
	overlayPath := filepath.Join(cfg.Node.DataDir, settings.OverlayFileName)
	overlay, overlayErr := readOverlay(overlayPath)
	overlayApplied := false
	overlayValid := true
	if overlayErr == nil {
		merged, mergeErr := settings.MergeText(data, overlay, Config{})
		if mergeErr == nil {
			if _, mergeErr = Parse(merged); mergeErr == nil {
				var mergedConfig *Config
				mergedConfig, mergeErr = parse(merged, path, false)
				if mergeErr == nil {
					mergedConfig.Mesh.recordOverlayClosureSource(overlay)
					cfg = mergedConfig
					overlayApplied = true
				}
			}
		}
		if mergeErr != nil {
			overlayValid = false
			cfg.addWarning(invalidOverlayWarning(overlay, mergeErr))
		}
	} else if !os.IsNotExist(overlayErr) {
		overlayValid = false
		warning := fmt.Sprintf("settings: ignored unreadable %s: %v", settings.OverlayFileName, overlayErr)
		if errors.Is(overlayErr, fs.ErrPermission) && os.Geteuid() != 0 {
			warning += "; the operator overrides in it need root, so run with sudo to include them"
		}
		cfg.addWarning(warning)
	}
	cfg, err = finalizeLoadedConfig(cfg)
	if err != nil && overlayApplied {
		overlayValid = false
		baseConfig.addWarning(invalidOverlayWarning(overlay, err))
		cfg, err = finalizeLoadedConfig(baseConfig)
	}
	return cfg, overlayValid, err
}

func finalizeLoadedConfig(cfg *Config) (*Config, error) {
	if err := validateGatewaySitesOverlap(cfg); err != nil {
		return nil, err
	}
	warnContentFolder(cfg)
	warnNamedPeersWithoutMembers(cfg)
	warnUnhostedPublishTopics(cfg)
	warnPendingPublicationDelivery(cfg)
	if v := os.Getenv("ANVIL_IDENTITY_WIF"); v != "" {
		cfg.Identity.WIF = v
	}
	if v := os.Getenv("ANVIL_TAAL_API_KEY"); v != "" {
		cfg.ARC.SecondaryAPIKey, cfg.ARC.SecondaryEnabled = v, true
	}
	if err := finalizeARCBroadcasters(&cfg.ARC, &cfg.Providers); err != nil {
		return nil, err
	}
	// Derive API auth token from WIF if not explicitly set.
	// HMAC(key=WIF, msg="anvil-api-auth") → deterministic 32-byte hex token.
	// Anyone who knows the WIF can compute this — which is the right trust model
	// because the WIF IS the root of trust for the node.
	if cfg.API.AuthToken == "" && cfg.Identity.WIF != "" {
		cfg.API.AuthToken = deriveAuthToken(cfg.Identity.WIF)
	}
	return cfg, nil
}

func warnInvalidAllowedPeerPoints(cfg *Config) {
	for _, peer := range cfg.Mesh.AllowedPeers {
		encoded, err := hex.DecodeString(peer)
		if err != nil {
			continue
		}
		if _, err = ec.ParsePubKey(encoded); err != nil {
			cfg.addWarning(fmt.Sprintf("mesh.allowed_peers: %q has compressed-key shape but is not a secp256k1 curve point", peer))
		}
	}
}

func warnNamedPeersWithoutMembers(cfg *Config) {
	if len(cfg.Mesh.AllowedPeers) != 0 {
		return
	}
	for _, peer := range cfg.Overlay.NamedPeers {
		if strings.TrimSpace(peer) != "" {
			cfg.addWarning("overlay.named_peers is set but mesh.allowed_peers is empty; named peers cannot receive protected outputs")
			return
		}
	}
}

func invalidOverlayWarning(overlay []byte, err error) string {
	keys := settings.DocumentKeys(overlay, Config{})
	if len(keys) == 0 {
		return fmt.Sprintf("settings: ignored invalid %s: %v", settings.OverlayFileName, err)
	}
	return fmt.Sprintf("settings: ignored invalid %s; bad key(s): %s: %v", settings.OverlayFileName, strings.Join(keys, ", "), err)
}

func defaultConfig() *Config {
	return &Config{
		Node:    NodeConfig{Name: "anvil", DataDir: "/var/lib/anvil", Listen: "0.0.0.0:8333", APIListen: "0.0.0.0:9333"},
		Payment: PaymentConfig{LegacyFixedPayee: true},
		Wallet:  defaultWalletConfig(),
		Mesh:    defaultMeshConfig(),
		BSV:     BSVConfig{DefaultSeeds: true, DialTimeout: "10s", ReadTimeout: "30s", LargeTxReadTimeout: "120s", WriteTimeout: "10s", HeaderPeerTimeout: "15s", HeaderSyncIntervalSecs: 30, HeaderStaleAfterSecs: defaultHeaderStaleAfterSecs, HeaderRulesEnforce: true},
		ARC:     ARCConfig{Enabled: true, URL: defaultARCURL, SecondaryURL: DefaultSecondaryARCURL},
		// JungleBus is backwards-compatibility-only as of v3.0.0. The bespoke
		// SHIP/SLAP discovery + on-chain publish paths it powered have been
		// retired in favor of canonical BRC-88 SHIP/SLAP via go-sdk's LookupResolver
		// — see built-in federation. The TOML parser still accepts this section so
		// legacy anvil.toml files don't break, but every field below is a runtime
		// no-op. Default is disabled to avoid suggesting the old path is still active.
		JungleBus: JungleBusConfig{Enabled: false, URL: "junglebus.gorillapool.io"},
		Overlay:   OverlayConfig{Enabled: true, Topics: []string{"anvil:mainnet"}, BuiltinTopics: []string{"tm_uhrp", "tm_users", "tm_identity", "tm_kvstore", "tm_messagebox"}, TopicMaxBytes: 256 << 20, TopicQuotaWarnPercent: 80, EnableGASPSync: true, GASPPeers: GASPPeersMesh, GASPSyncIntervalSecs: 1800, GASPSyncRunTimeoutSecs: 600, GASPSyncBackoffMaxSecs: 86400, GASPMaxGraphNodes: 256, GASPMaxGraphBytes: 32 << 20, GASPPeerRequestsPerSec: 5, AdvertiseIntervalSecs: 1800},
		Mempool:   MempoolConfig{MaxTxSize: 1 << 20, TTLSeconds: 3600},
		Envelopes: EnvelopeConfig{MaxEphemeralTTL: 3600, MaxDurableSize: 65536, MaxDurableStoreMB: 10240, WarnAtPercent: 80, MaxFutureSkewSecs: 600},
		Messaging: defaultMessagingConfig(),
		API: APIConfig{RateLimit: 100, TrustProxyHops: 1, MessageboxRateLimit: 20, MessageboxRateBurst: 40,
			BRC31CertificateWait:   defaultBRC31CertificateWait.String(),
			BRC31PendingSessionTTL: defaultBRC31PendingSessionTTL.String(), BRC31MaxSessions: defaultBRC31MaxSessions,
			NoncePoolSize: 100, SSEHeartbeat: "25s", ProofRefreshInterval: "1m",
			ExplorerPublisher: DefaultExplorerPublisher,
			AppPayments:       AppPaymentConfig{AllowPassthrough: true, AllowSplit: true, AllowTokenGating: true, MaxAppPriceSats: 10000}},
		Gateway:       GatewayConfig{HTTPListen: defaultGatewayHTTPListen, IPACMEDirectory: defaultGatewayACMEDirectory, IPACMEProfile: defaultGatewayIPACMEProfile, TXTRatePerSec: 5, TXTRateBurst: 20, SiteRatePerSec: 50, SiteRateBurst: 200, TXTLookupTimeout: "3s", TXTNegativeTTL: "1m", TXTCacheEntries: 10000, ScopeScanTimeout: "2m", ScopeRetryTTL: "1m", ScopeMaxDepth: 4, ScopeMaxOutpoints: 2000, ScopeMaxBytes: 32 << 20, IndexMaxOrigins: 1000, IndexMaxOutpoints: 200000, IndexPollInterval: "30s", RegistrationPerIdentity: 10, RegistrationTotal: 1000},
		Content:       ContentConfig{CacheTTL: "24h", FetchTimeout: "15s", TrackInterval: "30s", TrackRetryMax: "30m", CredentialCacheTTL: "10m"},
		Spent:         SpentConfig{RequestGap: "1s", BackoffMax: "5m", RequestTimeout: "15s", UnconfirmedTTL: "60s"},
		Broadcast:     BroadcastConfig{RequestTimeout: "30s", WalkTimeout: "60s", Cooldown: "60s"},
		Stats:         StatsConfig{PublicTraffic: true},
		GoodNeighbour: GoodNeighbourConfig{AdvertMintsPerDay: 200, SendsPerHostPerMinute: 300, RefusalAlertPercent: 50},
		Monitor:       MonitorConfig{PingInterval: "10m", DiskFloorBytes: 1 << 30},
		Capbox:        defaultCapboxConfig(),
		Feeds:         defaultFeedsConfig(),
		Push:          defaultPushConfig(),
		Relay:         defaultRelayConfig(),
		OHTTP:         defaultOHTTPConfig(),
		Storage:       defaultStorageConfig(),
		Channels: ChannelsConfig{
			Enabled: false, CloseMarginBlocks: 144, DefaultLockBlocks: 1008, MaxLockBlocks: 8640,
			MinFeeSatoshis: 100, MinOutputSatoshis: 1, MaxPendingPerPayer: 4, MaxPending: 1000, MaxChannels: 10000,
			OpenExpirySeconds: 3600, MaxBEEFBytes: 1 << 20, StaleTipMinutes: 90, TerminalKeepBlocks: 144,
		},
		Upgrade: UpgradeConfig{Discovery: UpgradeDiscoveryHostedThenChain,
			DiscoveryAddress: DefaultReleaseDiscoveryAddress},
		ContentSources: ContentSourcesConfig{
			WhatsOnChain: ContentSourceConfig{RatePerSec: 3, Burst: 1, RequestTimeout: "20s", CooldownMin: "1m", CooldownMax: "1h"},
			BananaBlocks: ContentSourceConfig{RatePerSec: 4, Burst: 1, RequestTimeout: "20s", CooldownMin: "1m", CooldownMax: "1h"},
			Bitails:      ContentSourceConfig{RatePerSec: 10, Burst: 1, RequestTimeout: "20s", CooldownMin: "1m", CooldownMax: "1h"},
		},
	}
}

func applyScalarDefaults(cfg *Config) {
	if cfg.API.TrustProxyHops < 1 {
		cfg.API.TrustProxyHops = 1
	}
	if cfg.API.MessageboxRateLimit <= 0 {
		cfg.API.MessageboxRateLimit = 20
	}
	if cfg.API.MessageboxRateBurst <= 0 {
		cfg.API.MessageboxRateBurst = 40
	}
	if cfg.BSV.HeaderStaleAfterSecs == 0 {
		cfg.BSV.HeaderStaleAfterSecs = defaultHeaderStaleAfterSecs
	}
	if cfg.Messaging.TTLSeconds <= 0 {
		cfg.Messaging.TTLSeconds = 604800
	}
	if cfg.Messaging.MaxPairMessages <= 0 {
		cfg.Messaging.MaxPairMessages = 1000
	}
	if cfg.Messaging.MaxPairBytes <= 0 {
		cfg.Messaging.MaxPairBytes = 64 << 20
	}
	if cfg.Messaging.MaxStoreMessages <= 0 {
		cfg.Messaging.MaxStoreMessages = 1000000
	}
	if cfg.Messaging.MaxStoreBytes <= 0 {
		cfg.Messaging.MaxStoreBytes = 2 << 30
	}
	if cfg.Messaging.MaxInboxMessages < 0 {
		cfg.Messaging.MaxInboxMessages = 0
	}
	if cfg.Messaging.MaxInboxBytes < 0 {
		cfg.Messaging.MaxInboxBytes = 0
	}
}
