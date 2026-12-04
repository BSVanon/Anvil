package config

import "fmt"

// RelayBodyCeiling is the largest relay body the node accepts, the same
// 1 MiB as the queue send body cap (capbox.MaxBodyBytes; a test in the api
// package keeps the two equal).
const RelayBodyCeiling = 1 << 20

// RelayConfig is the [relay] table: the owner relay, a route that posts one
// body to a public queue on another host for an identity homed on this node,
// so the destination sees this node's address and not the client's.
type RelayConfig struct {
	// Enabled serves POST /relay/q. Default true. Off, it answers
	// ERR_RELAY_DISABLED.
	Enabled bool `toml:"enabled"`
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
}

func defaultRelayConfig() RelayConfig {
	return RelayConfig{Enabled: true, MaxBodyBytes: RelayBodyCeiling, PerOwnerPerMinute: 60, MaxInFlight: 64}
}

func finalizeRelay(c *RelayConfig) error {
	checks := []struct {
		key      string
		value    int64
		min, max int64
	}{
		{"max_body_bytes", int64(c.MaxBodyBytes), 1, RelayBodyCeiling},
		{"per_owner_per_minute", int64(c.PerOwnerPerMinute), 1, 6000},
		{"max_in_flight", int64(c.MaxInFlight), 1, 100000},
	}
	for _, check := range checks {
		if check.value < check.min || check.value > check.max {
			return fmt.Errorf("relay.%s must be from %d through %d, got %d", check.key, check.min, check.max, check.value)
		}
	}
	return nil
}
