package config

import (
	"fmt"
	"strings"
)

// LogConfig is the [log] table.
type LogConfig struct {
	// ClientAddresses is what a log line may carry of a client's address:
	// "off" (default, no address), "prefix" (IPv4 /24, IPv6 /48) or "full".
	// Messaging, queue, feed, claim, push, relay and OHTTP code never logs a
	// client address whatever this says. See docs/LOGGING_POLICY.md.
	ClientAddresses      string `toml:"client_addresses"`
	RepeatLimitPerMinute int    `toml:"repeat_limit_per_minute"`
}

func finalizeLog(c *LogConfig) error {
	v := strings.ToLower(strings.TrimSpace(c.ClientAddresses))
	switch v {
	case "", "off":
		c.ClientAddresses = "off"
	case "prefix", "full":
		c.ClientAddresses = v
	default:
		return fmt.Errorf("log.client_addresses must be off, prefix or full, got %q", c.ClientAddresses)
	}
	return nil
}
