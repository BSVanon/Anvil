package config

import (
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config/settings"
)

func TestOHTTPDefaultsAndOverrides(t *testing.T) {
	cfg, err := Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.OHTTP.Enabled || cfg.OHTTP.PerMinute != 600 ||
		cfg.OHTTP.MaxRequestBytes != OHTTPDefaultMaxRequestBytes ||
		cfg.OHTTP.MaxResponseBytes != 1<<20 || cfg.OHTTP.MaxInFlight != 64 ||
		cfg.OHTTP.SharedLimitFactor != 10 || cfg.OHTTP.KeyGraceMinutes != 1440 {
		t.Fatalf("OHTTP defaults = %+v", cfg.OHTTP)
	}
	cfg, err = Parse([]byte("[ohttp]\nenabled=false\nper_minute=7\nmax_request_bytes=2048\nmax_response_bytes=4096\nmax_in_flight=3\nshared_limit_factor=4\nkey_grace_minutes=9\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.OHTTP.Enabled || cfg.OHTTP.PerMinute != 7 || cfg.OHTTP.MaxRequestBytes != 2048 ||
		cfg.OHTTP.MaxResponseBytes != 4096 || cfg.OHTTP.MaxInFlight != 3 ||
		cfg.OHTTP.SharedLimitFactor != 4 || cfg.OHTTP.KeyGraceMinutes != 9 {
		t.Fatalf("OHTTP overrides = %+v", cfg.OHTTP)
	}
}

func TestOHTTPValidationAndConfigSetSchema(t *testing.T) {
	for _, line := range []string{
		"per_minute=0", "per_minute=60001", "max_request_bytes=1023",
		"max_request_bytes=67108865", "max_response_bytes=1023",
		"max_response_bytes=67108865", "max_in_flight=0", "max_in_flight=4097",
		"shared_limit_factor=0", "shared_limit_factor=101", "key_grace_minutes=0", "key_grace_minutes=525601",
	} {
		if _, err := Parse([]byte("[ohttp]\n" + line + "\n")); err == nil || !strings.Contains(err.Error(), "ohttp.") {
			t.Errorf("%s: error = %v", line, err)
		}
	}
	for _, assignment := range []string{
		"ohttp.enabled=false", "ohttp.per_minute=17", "ohttp.max_request_bytes=2048",
		"ohttp.max_response_bytes=4096", "ohttp.max_in_flight=8", "ohttp.shared_limit_factor=6",
		"ohttp.key_grace_minutes=5",
	} {
		if _, err := settings.ParseAssignment(Config{}, assignment); err != nil {
			t.Errorf("config set %q: %v", assignment, err)
		}
	}
}
