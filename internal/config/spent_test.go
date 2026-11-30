package config

import (
	"strings"
	"testing"
	"time"
)

func TestSpentConfigDefaultsAndOverrides(t *testing.T) {
	cfg, err := Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Spent.UnspentTTLDuration() != 30*time.Second || cfg.Spent.RatePerMin != 30 {
		t.Fatalf("defaults = ttl %v rate %d", cfg.Spent.UnspentTTLDuration(), cfg.Spent.RatePerMin)
	}
	cfg, err = Parse([]byte("[spent]\nunspent_ttl = \"45s\"\nrate_per_min = 12\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Spent.UnspentTTLDuration() != 45*time.Second || cfg.Spent.RatePerMin != 12 {
		t.Fatalf("overrides = ttl %v rate %d", cfg.Spent.UnspentTTLDuration(), cfg.Spent.RatePerMin)
	}
}

func TestSpentConfigRejectsInvalidTTL(t *testing.T) {
	_, err := Parse([]byte("[spent]\nunspent_ttl = \"never\"\n"))
	if err == nil || !strings.Contains(err.Error(), "spent.unspent_ttl") {
		t.Fatalf("error = %v", err)
	}
}
