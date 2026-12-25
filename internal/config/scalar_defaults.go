package config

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
