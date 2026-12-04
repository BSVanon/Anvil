package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/config/settings"
)

// Every relay.* key is settable with `anvil config set` and shows in
// `anvil config show` as an overlay value that restarts the node.
func TestConfigSetAcceptsEveryRelayKey(t *testing.T) {
	path := configCLIBase(t, "")
	values := map[string]string{
		"relay.enabled":                    "false",
		"relay.max_body_bytes":             "4096",
		"relay.per_owner_per_minute":       "7",
		"relay.max_in_flight":              "11",
		"relay.free_per_address_per_hour":  "12",
		"relay.free_per_identity_per_hour": "13",
		"relay.free_node_per_hour":         "14",
		"relay.per_host_per_minute":        "15",
	}
	for key, value := range values {
		out := captureStdout(t, func() {
			cmdConfig([]string{"set", "-config", path, key + "=" + value})
		})
		if !strings.Contains(out, `"applies": "restart"`) {
			t.Fatalf("set %s output = %q", key, out)
		}
	}
	show := captureStdout(t, func() { cmdConfig([]string{"show", "-config", path}) })
	var entries []settings.Entry
	if err := json.Unmarshal([]byte(show), &entries); err != nil {
		t.Fatal(err)
	}
	seen := map[string]string{}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Key, "relay.") && entry.Source == settings.SourceOverlay {
			seen[entry.Key] = strings.TrimSpace(strings.Trim(toText(entry.Value), `"`))
		}
	}
	for key, value := range values {
		if seen[key] != value {
			t.Errorf("%s = %q after set, want %q", key, seen[key], value)
		}
	}
}

func TestOwnerRelayIsBuiltFromSettings(t *testing.T) {
	if newOwnerRelay(config.RelayConfig{Enabled: false}) != nil {
		t.Fatal("a disabled relay was built")
	}
	r := newOwnerRelay(config.RelayConfig{Enabled: true, MaxBodyBytes: 1234, PerOwnerPerMinute: 5})
	if r == nil || r.MaxBodyBytes() != 1234 {
		t.Fatalf("relay = %v", r)
	}
}
