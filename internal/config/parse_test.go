package config

import "testing"

func TestParseUsesDaemonValidationWithoutEnvironment(t *testing.T) {
	t.Setenv("ANVIL_IDENTITY_WIF", "environment-secret")
	cfg, err := Parse([]byte("[node]\nmode=\"standard\"\n[api]\nrate_limit=7\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.API.RateLimit != 7 {
		t.Fatalf("rate_limit = %d", cfg.API.RateLimit)
	}
	if cfg.Identity.WIF != "" || cfg.API.AuthToken != "" {
		t.Fatal("Parse read environment or derived a token")
	}
	if _, err := Parse([]byte("[api]\nrate_limit=\"bad\"\n")); err == nil {
		t.Fatal("Parse accepted daemon-invalid TOML")
	}
}
