package config

import (
	"fmt"
	"time"
)

const (
	defaultBRC31CertificateWait      = 10 * time.Second
	defaultBRC31PendingSessionTTL    = 5 * time.Minute
	defaultBRC31MaxSessions          = 100_000
	defaultBRC31MaxSessionsPerSource = 10_000
)

// BRC31CertificateWaitDuration returns the validated certificate-exchange
// wait used by the BRC-31 middleware.
func (c APIConfig) BRC31CertificateWaitDuration() time.Duration {
	d, err := time.ParseDuration(c.BRC31CertificateWait)
	if err != nil || d <= 0 {
		return defaultBRC31CertificateWait
	}
	return d
}

func (c APIConfig) BRC31PendingSessionTTLDuration() time.Duration {
	d, err := time.ParseDuration(c.BRC31PendingSessionTTL)
	if err != nil || d <= 0 {
		return defaultBRC31PendingSessionTTL
	}
	return d
}

func (c APIConfig) BRC31MaxSessionsLimit() int {
	if c.BRC31MaxSessions <= 0 {
		return defaultBRC31MaxSessions
	}
	return c.BRC31MaxSessions
}

// BRC31MaxSessionsPerSourceLimit returns the validated per-source session
// cap. Unset, it is 10000, or api.brc31_max_sessions when that is smaller.
func (c APIConfig) BRC31MaxSessionsPerSourceLimit() int {
	if c.BRC31MaxPerSource <= 0 {
		return min(defaultBRC31MaxSessionsPerSource, c.BRC31MaxSessionsLimit())
	}
	return c.BRC31MaxPerSource
}

func finalizeAPI(c *APIConfig) error {
	if c.BRC31CertificateWait == "" {
		c.BRC31CertificateWait = defaultBRC31CertificateWait.String()
	}
	if c.BRC31PendingSessionTTL == "" {
		c.BRC31PendingSessionTTL = defaultBRC31PendingSessionTTL.String()
	}
	if c.BRC31MaxSessions == 0 {
		c.BRC31MaxSessions = defaultBRC31MaxSessions
	}
	d, err := time.ParseDuration(c.BRC31CertificateWait)
	if err != nil || d < time.Second || d > 30*time.Second {
		return fmt.Errorf("invalid api.brc31_certificate_wait %q: must be a duration from 1s through 30s", c.BRC31CertificateWait)
	}
	pendingTTL, err := time.ParseDuration(c.BRC31PendingSessionTTL)
	if err != nil || pendingTTL < time.Minute || pendingTTL > time.Hour {
		return fmt.Errorf("invalid api.brc31_pending_session_ttl %q: must be a duration from 1m through 1h", c.BRC31PendingSessionTTL)
	}
	if c.BRC31MaxSessions < 1_000 || c.BRC31MaxSessions > 1_000_000 {
		return fmt.Errorf("invalid api.brc31_max_sessions %d: must be from 1000 through 1000000", c.BRC31MaxSessions)
	}
	// An unset per-source cap follows a global cap set below its default, so
	// setting only api.brc31_max_sessions stays valid.
	if c.BRC31MaxPerSource == 0 {
		c.BRC31MaxPerSource = min(defaultBRC31MaxSessionsPerSource, c.BRC31MaxSessions)
	}
	if c.BRC31MaxPerSource < 100 || c.BRC31MaxPerSource > c.BRC31MaxSessions {
		return fmt.Errorf("invalid api.brc31_max_sessions_per_source %d: must be from 100 through api.brc31_max_sessions (%d)", c.BRC31MaxPerSource, c.BRC31MaxSessions)
	}
	return nil
}
