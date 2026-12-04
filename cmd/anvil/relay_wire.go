package main

import (
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/relay"
)

// newOwnerRelay builds the owner relay from [relay], or returns nil when it
// is off (POST /relay/q then answers ERR_RELAY_DISABLED).
func newOwnerRelay(c config.RelayConfig) *relay.Relay {
	if !c.Enabled {
		return nil
	}
	return relay.New(relay.Options{
		MaxBodyBytes: c.MaxBodyBytes, PerOwnerPerMinute: c.PerOwnerPerMinute, MaxInFlight: c.MaxInFlight,
		FreePerAddressPerHour: c.FreePerAddressPerHour, FreePerIdentityPerHour: c.FreePerIdentityPerHour,
		FreeNodePerHour: c.FreeNodePerHour, PerHostPerMinute: c.PerHostPerMinute,
	})
}
