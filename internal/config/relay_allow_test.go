package config

import (
	"strings"
	"testing"
)

func TestRelayAllowValidation(t *testing.T) {
	key := "02" + strings.Repeat("ab", 32)
	cfg, err := Parse([]byte("[relay]\nallow = \"Listed\"\nallowed_identities = [\"" + strings.ToUpper(key) + "\", \"" + key + "\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Relay.Allow != "listed" || len(cfg.Relay.AllowedIdentities) != 1 || cfg.Relay.AllowedIdentities[0] != key {
		t.Fatalf("parsed = %+v", cfg.Relay)
	}
	for _, mode := range []string{"operator", "open"} {
		if cfg, err := Parse([]byte("[relay]\nallow = \"" + mode + "\"\n")); err != nil || cfg.Relay.Allow != mode {
			t.Fatalf("allow %s: %v %+v", mode, err, cfg.Relay)
		}
	}
	for _, bad := range []string{
		`allow = "everyone"`,
		`allow = 1`,
		`allowed_identities = ["zz"]`,
		`allowed_identities = ["` + key[:64] + `"]`,
		`allowed_identities = ["04` + strings.Repeat("ab", 32) + `"]`,
		`allowed_identities = ["` + key + key[2:] + `"]`,
	} {
		_, err := Parse([]byte("[relay]\n" + bad + "\n"))
		if err == nil {
			t.Errorf("accepted %s", bad)
		} else if strings.Contains(err.Error(), key) {
			t.Errorf("error echoes the key: %v", err)
		}
	}
	if _, err := Parse([]byte("[relay]\nallow = \"everyone\"\n")); err == nil || !strings.Contains(err.Error(), "relay.allow") {
		t.Errorf("bad mode error = %v, want it to name relay.allow", err)
	}
}
