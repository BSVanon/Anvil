package config

import "github.com/BSVanon/Anvil/internal/handles"

type HandlesConfig struct {
	ManifestCacheSecs   int      `toml:"manifest_cache_secs"`
	ManifestTimeoutSecs int      `toml:"manifest_timeout_secs"`
	TrustPins           []string `toml:"trust_pins"`
}

func defaultHandlesConfig() HandlesConfig {
	return HandlesConfig{
		ManifestCacheSecs:   handles.DefaultManifestCacheSecs,
		ManifestTimeoutSecs: handles.DefaultManifestTimeoutSecs,
	}
}

func finalizeHandles(h HandlesConfig) error {
	if err := validateInt("handles.manifest_cache_secs", h.ManifestCacheSecs, 30, 3600); err != nil {
		return err
	}
	if err := validateInt("handles.manifest_timeout_secs", h.ManifestTimeoutSecs, 1, 10); err != nil {
		return err
	}
	return handles.ValidateTrustPins(h.TrustPins)
}
