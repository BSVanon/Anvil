package config

import (
	"fmt"
	"strings"

	"github.com/BSVanon/Anvil/internal/txrelay"
)

const (
	defaultARCURL            = "https://arc.gorillapool.io"
	defaultBSVBroadcasterURL = "https://broadcast.bsvblockchain.tech"
	defaultWhatsOnChainURL   = "https://api.whatsonchain.com/v1/bsv/main"
	defaultBitailsURL        = "https://api.bitails.io"
	defaultBananaBlocksURL   = "https://bananablocks.com/api/v1"
)

// BroadcasterConfig is the TOML shape and the txrelay constructor input.
type BroadcasterConfig = txrelay.BroadcasterEndpoint

// ARCConfig keeps the legacy primary and secondary ARC keys while exposing the effective
// ordered broadcaster list used at runtime.
type ARCConfig struct {
	Enabled          bool                `toml:"enabled"`
	URL              string              `toml:"url"`
	APIKey           string              `toml:"api_key"`
	SecondaryEnabled bool                `toml:"taal_enabled"`
	SecondaryURL     string              `toml:"taal_url"`
	SecondaryAPIKey  string              `toml:"taal_api_key"`
	Broadcasters     []BroadcasterConfig `toml:"broadcasters"`
}

var validBroadcasterKinds = map[string]bool{
	txrelay.BroadcasterARC:            true,
	txrelay.BroadcasterBSVBroadcaster: true,
	txrelay.BroadcasterWhatsOnChain:   true,
	txrelay.BroadcasterBitails:        true,
	txrelay.BroadcasterBananaBlocks:   true,
}

func finalizeARCBroadcasters(arc *ARCConfig, providers *ProvidersConfig) error {
	explicit := arc.Broadcasters != nil
	if explicit {
		if arc.SecondaryEnabled {
			return fmt.Errorf("[arc] broadcasters conflicts with taal_enabled; remove taal_enabled or broadcasters")
		}
		if arc.URL != defaultARCURL {
			return fmt.Errorf("[arc] broadcasters conflicts with url; remove url or broadcasters")
		}
		if len(arc.Broadcasters) < 1 || len(arc.Broadcasters) > 8 {
			return fmt.Errorf("[arc] broadcasters must contain 1 to 8 entries")
		}
	} else if arc.Enabled {
		arc.Broadcasters = []BroadcasterConfig{{
			Kind: txrelay.BroadcasterARC, URL: arc.URL, APIKey: arc.APIKey,
		}}
		if arc.SecondaryEnabled && arc.SecondaryURL != "" {
			arc.Broadcasters = append(arc.Broadcasters, BroadcasterConfig{
				Kind: txrelay.BroadcasterARC, URL: arc.SecondaryURL, APIKey: arc.SecondaryAPIKey,
			})
		}
		arc.Broadcasters = append(arc.Broadcasters,
			BroadcasterConfig{Kind: txrelay.BroadcasterBSVBroadcaster, URL: defaultBSVBroadcasterURL},
			BroadcasterConfig{Kind: txrelay.BroadcasterWhatsOnChain, URL: providerBase(providers.WhatsOnChainURL, defaultWhatsOnChainURL)},
			BroadcasterConfig{Kind: txrelay.BroadcasterBitails, URL: providerBase(providers.BitailsURL, defaultBitailsURL)},
			BroadcasterConfig{Kind: txrelay.BroadcasterBananaBlocks, URL: providerBase(providers.BananaBlocksURL, defaultBananaBlocksURL)},
		)
	}

	if explicit {
		for i := range arc.Broadcasters {
			endpoint := &arc.Broadcasters[i]
			switch endpoint.Kind {
			case txrelay.BroadcasterWhatsOnChain:
				endpoint.URL = providerBase(endpoint.URL, providerBase(providers.WhatsOnChainURL, defaultWhatsOnChainURL))
			case txrelay.BroadcasterBitails:
				endpoint.URL = providerBase(endpoint.URL, providerBase(providers.BitailsURL, defaultBitailsURL))
			case txrelay.BroadcasterBananaBlocks:
				endpoint.URL = providerBase(endpoint.URL, providerBase(providers.BananaBlocksURL, defaultBananaBlocksURL))
			}
		}
	}

	seen := make(map[string]bool, len(arc.Broadcasters))
	for i := range arc.Broadcasters {
		endpoint := &arc.Broadcasters[i]
		if !validBroadcasterKinds[endpoint.Kind] {
			return fmt.Errorf("[arc] broadcasters entry %d has unknown kind %q", i+1, endpoint.Kind)
		}
		if (endpoint.Kind == txrelay.BroadcasterARC || endpoint.Kind == txrelay.BroadcasterBSVBroadcaster) && endpoint.URL == "" {
			return fmt.Errorf("[arc] broadcasters entry %d kind %q requires url", i+1, endpoint.Kind)
		}
		if err := validateProviderBaseURL(endpoint.URL); err != nil {
			return fmt.Errorf("[arc] broadcasters entry %d url: %w", i+1, err)
		}
		endpoint.URL = strings.TrimRight(endpoint.URL, "/")
		duplicateKey := endpoint.Kind + "\x00" + endpoint.URL
		if seen[duplicateKey] {
			return fmt.Errorf("[arc] broadcasters entry %d duplicates an earlier kind and url", i+1)
		}
		seen[duplicateKey] = true
	}
	if !arc.Enabled {
		arc.Broadcasters = nil
	}
	return nil
}

func providerBase(configured, fallback string) string {
	if configured != "" {
		return configured
	}
	return fallback
}
