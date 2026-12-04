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
		MaxBodyBytes: c.MaxBodyBytes, PriceSats: c.PriceSats, PerOwnerPerMinute: c.PerOwnerPerMinute, MaxInFlight: c.MaxInFlight,
		FreePerAddressPerHour: c.FreePerAddressPerHour, FreePerIdentityPerHour: c.FreePerIdentityPerHour,
		FreeNodePerHour: c.FreeNodePerHour, PerHostPerMinute: c.PerHostPerMinute,
	})
}

func endpointPricesWithRelay(prices map[string]int, c config.RelayConfig) map[string]int {
	out := make(map[string]int, len(prices)+1)
	for path, price := range prices {
		out[path] = price
	}
	if c.Enabled {
		out["/relay/q"] = c.PriceSats
	}
	return out
}
