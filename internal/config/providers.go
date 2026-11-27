package config

import (
	"fmt"
	"net/url"
	"strings"
)

// ProvidersConfig configures the ordered list of outside providers Anvil
// falls back to for a transaction's raw bytes and merkle proof, once its
// own local tx folder (ContentConfig.TxFolder) and the existing P2P/ARC
// sources have nothing. See internal/txsource.
type ProvidersConfig struct {
	// Order lists provider names to try, in order: "whatsonchain",
	// "bananablocks", "bitails". Unset (nil) means the default order
	// above. An empty list, an unrecognized name, or the same name listed
	// twice is a config error.
	Order []string `toml:"order"`

	// Base URL overrides, for tests and self-hosting a compatible mirror:
	// an http:// or https:// base URL, with no query string or fragment.
	// Empty keeps that provider's public default. These do not change
	// internal/content's or internal/spv's separate, pre-existing
	// WhatsOnChain base-URL settings (content.NewServer's wocURL
	// parameter, spv.ProofFetcher.SetBaseURL) — those keep working exactly
	// as before.
	WhatsOnChainURL string `toml:"whatsonchain_url"`
	BananaBlocksURL string `toml:"bananablocks_url"`
	BitailsURL      string `toml:"bitails_url"`
}

// defaultProviderOrder is the order Anvil tries providers in when
// [providers].order is unset. Kept as plain string literals (matching
// this file's own validProviderNames) rather than importing
// internal/txsource's name constants, the same way other config files in
// this package validate against literals without importing the consuming
// package (e.g. mesh_pex.go's ws/wss scheme check).
var defaultProviderOrder = []string{"whatsonchain", "bananablocks", "bitails"}

var validProviderNames = map[string]bool{"whatsonchain": true, "bananablocks": true, "bitails": true}

// finalizeProviders applies [providers]'s default order and validates it,
// and lightly validates any base-URL overrides.
func finalizeProviders(c *ProvidersConfig) error {
	if c.Order == nil {
		c.Order = append([]string(nil), defaultProviderOrder...)
	} else {
		if len(c.Order) == 0 {
			return fmt.Errorf("[providers] order must not be empty; omit it to use the default order")
		}
		seen := make(map[string]bool, len(c.Order))
		for _, name := range c.Order {
			if !validProviderNames[name] {
				return fmt.Errorf("[providers] order: unknown provider %q (want whatsonchain, bananablocks or bitails)", name)
			}
			if seen[name] {
				return fmt.Errorf("[providers] order: %q listed more than once", name)
			}
			seen[name] = true
		}
	}
	for key, raw := range map[string]string{
		"providers.whatsonchain_url": c.WhatsOnChainURL,
		"providers.bananablocks_url": c.BananaBlocksURL,
		"providers.bitails_url":      c.BitailsURL,
	} {
		if err := validateProviderBaseURL(raw); err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
	}
	return nil
}

// validateProviderBaseURL accepts an empty override (keep the default) or
// an http(s) URL with a host and nothing else unusual as a base URL.
// http:// is the operator's choice and stays allowed.
//
// A query string or fragment is refused: each request path is appended to
// the base URL, so it would land inside the query or fragment and the
// request would go somewhere other than the provider's endpoint. Any "?"
// or "#" in a URL starts one, so the raw string is checked before it is
// parsed, and the error never repeats the URL, since a query may carry an
// API key.
func validateProviderBaseURL(raw string) error {
	if raw == "" {
		return nil
	}
	if strings.ContainsAny(raw, "?#") {
		return fmt.Errorf("must not contain a query string or fragment; give only the base URL, request paths are appended to it")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("scheme must be http:// or https://")
	}
	if u.Host == "" {
		return fmt.Errorf("host is required")
	}
	if u.User != nil {
		return fmt.Errorf("userinfo is not allowed; configure credentials with api_key")
	}
	return nil
}
