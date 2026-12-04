package config

import "fmt"

const (
	// OHTTPDefaultMaxRequestBytes is the largest existing JSON route body
	// (10 MiB) plus room for Binary HTTP and HPKE framing.
	OHTTPDefaultMaxRequestBytes  = (10 << 20) + (16 << 10)
	OHTTPDefaultMaxResponseBytes = 1 << 20
)

// OHTTPConfig controls the RFC 9458 gateway for this node's own routes.
type OHTTPConfig struct {
	Enabled           bool `toml:"enabled"`
	PerMinute         int  `toml:"per_minute"`
	MaxRequestBytes   int  `toml:"max_request_bytes"`
	MaxResponseBytes  int  `toml:"max_response_bytes"`
	MaxInFlight       int  `toml:"max_in_flight"`
	SharedLimitFactor int  `toml:"shared_limit_factor"`
	KeyGraceMinutes   int  `toml:"key_grace_minutes"`
}

func defaultOHTTPConfig() OHTTPConfig {
	return OHTTPConfig{
		Enabled:           true,
		PerMinute:         600,
		MaxRequestBytes:   OHTTPDefaultMaxRequestBytes,
		MaxResponseBytes:  OHTTPDefaultMaxResponseBytes,
		MaxInFlight:       64,
		SharedLimitFactor: 10,
		KeyGraceMinutes:   1440,
	}
}

func finalizeOHTTP(c *OHTTPConfig) error {
	checks := []struct {
		key      string
		value    int64
		min, max int64
	}{
		{"per_minute", int64(c.PerMinute), 1, 60000},
		{"max_request_bytes", int64(c.MaxRequestBytes), 1024, 64 << 20},
		{"max_response_bytes", int64(c.MaxResponseBytes), 1024, 64 << 20},
		{"max_in_flight", int64(c.MaxInFlight), 1, 4096},
		{"shared_limit_factor", int64(c.SharedLimitFactor), 1, 100},
		{"key_grace_minutes", int64(c.KeyGraceMinutes), 1, 525600},
	}
	for _, check := range checks {
		if check.value < check.min || check.value > check.max {
			return fmt.Errorf("ohttp.%s must be from %d through %d, got %d", check.key, check.min, check.max, check.value)
		}
	}
	return nil
}
