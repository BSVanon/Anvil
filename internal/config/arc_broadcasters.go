package config

import (
	"fmt"
	"strings"

	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/BSVanon/Anvil/internal/txrelay"
)

// Mainnet's default broadcaster and provider bases (internal/chainnet).
var (
	defaultARCURL            = chainnet.For(chainnet.Mainnet).ARCURL
	defaultBSVBroadcasterURL = chainnet.For(chainnet.Mainnet).BSVBroadcasterURL
	defaultWhatsOnChainURL   = chainnet.For(chainnet.Mainnet).WhatsOnChainURL
	defaultBitailsURL        = chainnet.For(chainnet.Mainnet).BitailsURL
	defaultBananaBlocksURL   = chainnet.For(chainnet.Mainnet).BananaBlocksURL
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

	network chainnet.Network // set from [bsv] network before decoding; "" is mainnet
}

var validBroadcasterKinds = map[string]bool{
	txrelay.BroadcasterARC:            true,
	txrelay.BroadcasterBSVBroadcaster: true,
	txrelay.BroadcasterWhatsOnChain:   true,
	txrelay.BroadcasterBitails:        true,
	txrelay.BroadcasterBananaBlocks:   true,
}

func finalizeARCBroadcasters(arc *ARCConfig, providers *ProvidersConfig) error {
	net := chainnet.For(arc.network)
	explicit := arc.Broadcasters != nil
	if explicit {
		if arc.SecondaryEnabled {
			return fmt.Errorf("[arc] broadcasters conflicts with taal_enabled; remove taal_enabled or broadcasters")
		}
		if arc.URL != net.ARCURL {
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
		// A network with no confirmed endpoint for a provider (testnet) has
		// an empty default for it: that default walk entry is left out. The
		// primary ARC entry above is kept as configured.
		arc.Broadcasters = append(arc.Broadcasters, withoutEmptyDefaults([]BroadcasterConfig{
			{Kind: txrelay.BroadcasterBSVBroadcaster, URL: net.BSVBroadcasterURL},
			{Kind: txrelay.BroadcasterWhatsOnChain, URL: providerBase(providers.WhatsOnChainURL, net.WhatsOnChainURL)},
			{Kind: txrelay.BroadcasterBitails, URL: providerBase(providers.BitailsURL, net.BitailsURL)},
			{Kind: txrelay.BroadcasterBananaBlocks, URL: providerBase(providers.BananaBlocksURL, net.BananaBlocksURL)},
		})...)
	}

	if explicit {
		for i := range arc.Broadcasters {
			endpoint := &arc.Broadcasters[i]
			switch endpoint.Kind {
			case txrelay.BroadcasterWhatsOnChain:
				endpoint.URL = providerBase(endpoint.URL, providerBase(providers.WhatsOnChainURL, net.WhatsOnChainURL))
			case txrelay.BroadcasterBitails:
				endpoint.URL = providerBase(endpoint.URL, providerBase(providers.BitailsURL, net.BitailsURL))
			case txrelay.BroadcasterBananaBlocks:
				endpoint.URL = providerBase(endpoint.URL, providerBase(providers.BananaBlocksURL, net.BananaBlocksURL))
			}
		}
	}

	seen := make(map[string]bool, len(arc.Broadcasters))
	for i := range arc.Broadcasters {
		endpoint := &arc.Broadcasters[i]
		if !validBroadcasterKinds[endpoint.Kind] {
			return fmt.Errorf("[arc] broadcasters entry %d has unknown kind %q", i+1, endpoint.Kind)
		}
		// Every kind needs a URL; a provider kind gets its network's default
		// above, which is empty only for a provider off on testnet.
		if endpoint.URL == "" {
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

// withoutEmptyDefaults drops the default walk entries whose URL is empty,
// which happens only for a provider with no endpoint on the node's network.
// On mainnet every default is set, so the walk is unchanged.
func withoutEmptyDefaults(list []BroadcasterConfig) []BroadcasterConfig {
	kept := list[:0]
	for _, endpoint := range list {
		if endpoint.URL != "" {
			kept = append(kept, endpoint)
		}
	}
	return kept
}
