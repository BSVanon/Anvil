package config

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"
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
	if keys := undecodedContentKeys(md); len(keys) > 0 {
		log.Printf("content: unknown [content] key(s), check for a typo: %s", strings.Join(keys, ", "))
	}
	if err := finalizeCertGate(data, cfg); err != nil {
		return nil, err
	}
	applyScalarDefaults(cfg)
	if err := normalizeMessagingPrivacy(&cfg.Messaging); err != nil {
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
	if err := finalizeContent(&cfg.Content); err != nil {
		return nil, err
	}
	if err := finalizeProviders(&cfg.Providers); err != nil {
		return nil, err
	}
	if err := finalizeMeshConfig(&cfg.Mesh, cfg.Foundry); err != nil {
		return nil, err
	}
	if finalizeARC {
		if err := finalizeARCBroadcasters(&cfg.ARC, &cfg.Providers); err != nil {
			return nil, err
		}
	}
	cfg.BSV.Nodes = ensureFallbackSeeds(cfg.BSV.Nodes)
	cfg.BSV.HeaderFallbackPeers = ensureHeaderFallbackPeers(cfg.BSV.HeaderFallbackPeers, cfg.Node.PublicURL, cfg.BSV.HeaderFallbackDisabled, len(cfg.Overlay.NamedPeers) > 0)
	return cfg, nil
}

// Load retains the daemon's path-dependent checks, environment overrides, and
// derived authentication token after the byte-only parse.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	cfg, err := parse(data, path, false)
	if err != nil {
		return nil, err
	}
	if err := validateGatewaySitesOverlap(cfg); err != nil {
		return nil, err
	}
	warnContentFolder(&cfg.Content)
	if v := os.Getenv("ANVIL_IDENTITY_WIF"); v != "" {
		cfg.Identity.WIF = v
	}
	if v := os.Getenv("ANVIL_TAAL_API_KEY"); v != "" {
		cfg.ARC.TAALAPIKey, cfg.ARC.TAALEnabled = v, true
	}
	if err := finalizeARCBroadcasters(&cfg.ARC, &cfg.Providers); err != nil {
		return nil, err
	}
	if cfg.API.AuthToken == "" && cfg.Identity.WIF != "" {
		cfg.API.AuthToken = deriveAuthToken(cfg.Identity.WIF)
	}
	return cfg, nil
}

func defaultConfig() *Config {
	return &Config{
		Node:      NodeConfig{Name: "anvil", DataDir: "/var/lib/anvil", Listen: "0.0.0.0:8333", APIListen: "0.0.0.0:9333"},
		Mesh:      defaultMeshConfig(),
		BSV:       BSVConfig{Nodes: append([]string(nil), defaultBSVSeeds...), HeaderSyncIntervalSecs: 30, HeaderStaleAfterSecs: defaultHeaderStaleAfterSecs, HeaderRulesEnforce: true},
		ARC:       ARCConfig{Enabled: true, URL: defaultARCURL, TAALURL: defaultTAALURL},
		JungleBus: JungleBusConfig{Enabled: false, URL: "junglebus.gorillapool.io"},
		Overlay:   OverlayConfig{Enabled: true, Topics: []string{"anvil:mainnet"}, EnableGASPSync: true, GASPSyncIntervalSecs: 1800, GASPSyncRunTimeoutSecs: 600, AdvertiseIntervalSecs: 1800},
		Mempool:   MempoolConfig{MaxTxSize: 1 << 20, TTLSeconds: 3600},
		Envelopes: EnvelopeConfig{MaxEphemeralTTL: 3600, MaxDurableSize: 65536, MaxDurableStoreMB: 10240, WarnAtPercent: 80},
		Messaging: defaultMessagingConfig(),
		API: APIConfig{RateLimit: 100, TrustProxyHops: 1, MessageboxRateLimit: 20, MessageboxRateBurst: 40, NoncePoolSize: 100,
			AppPayments: AppPaymentConfig{AllowPassthrough: true, AllowSplit: true, AllowTokenGating: true, MaxAppPriceSats: 10000}},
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
