package config

import (
	"fmt"
	"time"
)

const (
	defaultSpentUnspentTTL = 30 * time.Second
	defaultSpentRatePerMin = 30
)

// SpentConfig controls the public verified spent-status route.
type SpentConfig struct {
	UnspentTTL     string `toml:"unspent_ttl"`
	RatePerMin     int    `toml:"rate_per_min"`
	RequestGap     string `toml:"request_gap"`
	BackoffMax     string `toml:"backoff_max"`
	RequestTimeout string `toml:"request_timeout"`
	UnconfirmedTTL string `toml:"unconfirmed_ttl"`

	unspentDuration time.Duration
}

func (c SpentConfig) RequestGapDuration() time.Duration     { return durationValue(c.RequestGap) }
func (c SpentConfig) BackoffMaxDuration() time.Duration     { return durationValue(c.BackoffMax) }
func (c SpentConfig) RequestTimeoutDuration() time.Duration { return durationValue(c.RequestTimeout) }
func (c SpentConfig) UnconfirmedTTLDuration() time.Duration { return durationValue(c.UnconfirmedTTL) }

func (c SpentConfig) UnspentTTLDuration() time.Duration {
	if c.unspentDuration > 0 {
		return c.unspentDuration
	}
	return defaultSpentUnspentTTL
}

func finalizeSpent(c *SpentConfig) error {
	if c.UnspentTTL == "" {
		c.UnspentTTL = defaultSpentUnspentTTL.String()
	}
	d, err := time.ParseDuration(c.UnspentTTL)
	if err != nil || d <= 0 {
		return fmt.Errorf("invalid spent.unspent_ttl %q: must be a positive duration", c.UnspentTTL)
	}
	c.unspentDuration = d
	if c.RatePerMin <= 0 {
		c.RatePerMin = defaultSpentRatePerMin
	}
	return nil
}
