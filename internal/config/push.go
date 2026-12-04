package config

import "fmt"

// PushConfig is the [push] table: Web Push wake-ups for the devices of a
// messagebox owner. A push is contentless: it tells a device to fetch, and
// carries no sender, size, scope or content.
type PushConfig struct {
	// Enabled serves the device routes (POST /registerDevice, GET /devices,
	// POST /unregisterDevice) and sends pushes. Default true. Off, the
	// routes answer ERR_PUSH_DISABLED and nothing is sent.
	Enabled bool `toml:"enabled"`
	// CoalesceSeconds is the window within which a device gets at most one
	// push. Default 30, at least 1.
	CoalesceSeconds int `toml:"coalesce_seconds"`
	// MaxDevicesPerOwner bounds the subscriptions one identity holds.
	// Default 10.
	MaxDevicesPerOwner int `toml:"max_devices_per_owner"`
	// MaxSubscriptions bounds the subscriptions on the whole node.
	// Default 10000.
	MaxSubscriptions int `toml:"max_subscriptions"`
}

func defaultPushConfig() PushConfig {
	return PushConfig{Enabled: true, CoalesceSeconds: 30, MaxDevicesPerOwner: 10, MaxSubscriptions: 10000}
}

func finalizePush(c *PushConfig) error {
	checks := []struct {
		key      string
		value    int64
		min, max int64
	}{
		{"coalesce_seconds", int64(c.CoalesceSeconds), 1, 86400},
		{"max_devices_per_owner", int64(c.MaxDevicesPerOwner), 1, 1000},
		{"max_subscriptions", int64(c.MaxSubscriptions), 1, 10000000},
	}
	for _, check := range checks {
		if check.value < check.min || check.value > check.max {
			return fmt.Errorf("push.%s must be from %d through %d, got %d", check.key, check.min, check.max, check.value)
		}
	}
	return nil
}
