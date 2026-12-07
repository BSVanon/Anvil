package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/config/settings"
)

// relay.allowed_identities is a list key; it round-trips through
// `anvil config set` and show (the admin settings route shares the store).
func TestConfigSetRelayAllowedIdentitiesRoundTrip(t *testing.T) {
	path := configCLIBase(t, "")
	key := "02" + strings.Repeat("cd", 32)
	out := captureStdout(t, func() {
		cmdConfig([]string{"set", "-config", path, `relay.allowed_identities=["` + key + `"]`})
	})
	if !strings.Contains(out, `"applies": "restart"`) {
		t.Fatalf("set output = %q", out)
	}
	show := captureStdout(t, func() { cmdConfig([]string{"show", "-config", path}) })
	var entries []settings.Entry
	if err := json.Unmarshal([]byte(show), &entries); err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Key == "relay.allowed_identities" {
			if entry.Source != settings.SourceOverlay || !strings.Contains(toText(entry.Value), key) {
				t.Fatalf("entry = %+v", entry)
			}
			return
		}
	}
	t.Fatal("relay.allowed_identities is not in config show")
}

// An install or config assignment that names a bad mode or key is refused by
// the same validation the node applies at start.
func TestRelayAllowAssignmentsAreValidated(t *testing.T) {
	for _, assignment := range []string{`relay.allow="everyone"`, `relay.allowed_identities=["abc"]`} {
		updated, err := applyDeployAssignments("[relay]\n", []string{assignment})
		if err == nil {
			_, err = config.Parse([]byte(updated))
		}
		if err == nil {
			t.Errorf("%s was accepted", assignment)
		}
	}
	updated, err := applyDeployAssignments("[relay]\n", []string{`relay.allow="open"`})
	if err != nil {
		t.Fatal(err)
	}
	if cfg, err := config.Parse([]byte(updated)); err != nil || cfg.Relay.Allow != "open" {
		t.Fatalf("allow=open: %v %+v", err, cfg.Relay)
	}
}
