package config

import (
	"fmt"
	"strings"
)

// Relay access modes: who may use POST /relay/q.
const (
	RelayAllowOperator = "operator"
	RelayAllowListed   = "listed"
	RelayAllowOpen     = "open"
)

// RelayBodyCeiling is the largest relay body the node accepts, the same
// 1 MiB as the queue send body cap (capbox.MaxBodyBytes; a test in the api
// package keeps the two equal).
const RelayBodyCeiling = 1 << 20

// RelayConfig is the [relay] table: the owner relay, a route that posts one
// body to a public queue on another host for an admitted identity,
// so the destination sees this node's address and not the client's.
type RelayConfig struct {
	// Enabled serves POST /relay/q. Default true. Off, it answers
	// ERR_RELAY_DISABLED.
	Enabled bool `toml:"enabled"`
	// PriceSats is the BRC-105 price of one relay attempt after the free
	// allowance is spent. Default 10; node fees are not refunded.
	PriceSats int `toml:"price_sats"`
	// MaxBodyBytes bounds the body one relay forwards. Default 1048576, the
	// queue send body cap, which is also the ceiling.
	MaxBodyBytes int `toml:"max_body_bytes"`
	// PerOwnerPerMinute bounds the relays one identity makes a minute.
	// Default 60.
	PerOwnerPerMinute int `toml:"per_owner_per_minute"`
	// MaxInFlight bounds the relays in flight node-wide; one identity has at
	// most 4 in flight. Over either, the route answers 429 ERR_RELAY_BUSY.
	// Default 64.
	MaxInFlight int `toml:"max_in_flight"`
	// FreePerAddressPerHour bounds free relays from one client address. IPv6
	// addresses are grouped by /64. Default 120.
	FreePerAddressPerHour int `toml:"free_per_address_per_hour"`
	// FreePerIdentityPerHour bounds free relays from one identity. Default 120.
	FreePerIdentityPerHour int `toml:"free_per_identity_per_hour"`
	// FreeNodePerHour is the node-wide free-relay backstop. Default 3600.
	FreeNodePerHour int `toml:"free_node_per_hour"`
	// PerHostPerMinute bounds relays to one destination host and port. Default
	// 300, matching the good-neighbour per-host default.
	PerHostPerMinute int `toml:"per_host_per_minute"`
	// Allow is who may use the relay: "operator" (the operator's identity
	// keys only; the default), "listed" (the operator plus
	// AllowedIdentities) or "open" (any identity the node admits).
	Allow string `toml:"allow"`
	// AllowedIdentities are the 33-byte compressed public keys, in hex, that
	// may use the relay when Allow is "listed". The operator is always allowed.
	AllowedIdentities []string `toml:"allowed_identities"`
}

func defaultRelayConfig() RelayConfig {
	return RelayConfig{Enabled: true, PriceSats: 10, MaxBodyBytes: RelayBodyCeiling, PerOwnerPerMinute: 60, MaxInFlight: 64,
		FreePerAddressPerHour: 120, FreePerIdentityPerHour: 120, FreeNodePerHour: 3600, PerHostPerMinute: 300, Allow: RelayAllowOperator}
}

func finalizeRelay(c *RelayConfig) error {
	if err := finalizeRelayAccess(c); err != nil {
		return err
	}
	checks := []struct {
		key      string
		value    int64
		min, max int64
	}{
		{"max_body_bytes", int64(c.MaxBodyBytes), 1, RelayBodyCeiling},
		{"price_sats", int64(c.PriceSats), 1, 100000000},
		{"per_owner_per_minute", int64(c.PerOwnerPerMinute), 1, 6000},
		{"max_in_flight", int64(c.MaxInFlight), 1, 100000},
		{"free_per_address_per_hour", int64(c.FreePerAddressPerHour), 1, 1000000},
		{"free_per_identity_per_hour", int64(c.FreePerIdentityPerHour), 1, 1000000},
		{"free_node_per_hour", int64(c.FreeNodePerHour), 1, 1000000},
		{"per_host_per_minute", int64(c.PerHostPerMinute), 1, 1000000},
	}
	for _, check := range checks {
		if check.value < check.min || check.value > check.max {
			return fmt.Errorf("relay.%s must be from %d through %d, got %d", check.key, check.min, check.max, check.value)
		}
	}
	return nil
}

// finalizeRelayAccess validates relay.allow and normalizes
// relay.allowed_identities: lowercase, trimmed, deduplicated, first-seen order.
func finalizeRelayAccess(c *RelayConfig) error {
	c.Allow = strings.ToLower(strings.TrimSpace(c.Allow))
	if c.Allow == "" {
		c.Allow = RelayAllowOperator
	}
	switch c.Allow {
	case RelayAllowOperator, RelayAllowListed, RelayAllowOpen:
	default:
		return fmt.Errorf("relay.allow must be %q, %q or %q, got %q", RelayAllowOperator, RelayAllowListed, RelayAllowOpen, c.Allow)
	}
	seen := make(map[string]struct{}, len(c.AllowedIdentities))
	var ids []string
	for _, raw := range c.AllowedIdentities {
		id := strings.ToLower(strings.TrimSpace(raw))
		if !isCompressedPubKeyHex(id) {
			return fmt.Errorf("relay.allowed_identities: entry is not a valid compressed public key in hex")
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	c.AllowedIdentities = ids
	return nil
}
