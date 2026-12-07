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
		"relay.price_sats":                 "16",
		"relay.max_body_bytes":             "4096",
		"relay.per_owner_per_minute":       "7",
		"relay.max_in_flight":              "11",
		"relay.free_per_address_per_hour":  "12",
		"relay.free_per_identity_per_hour": "13",
		"relay.free_node_per_hour":         "14",
		"relay.per_host_per_minute":        "15",
		"relay.allow":                      "listed",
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
	r := newOwnerRelay(config.RelayConfig{Enabled: true, PriceSats: 17, MaxBodyBytes: 1234, PerOwnerPerMinute: 5})
	if r == nil || r.MaxBodyBytes() != 1234 || r.PriceSats() != 17 {
		t.Fatalf("relay = %v", r)
	}
}

func TestRelayPriceFlowsThroughInstallAssignmentsAndEndpointPricing(t *testing.T) {
	rendered := "[relay]\nprice_sats = 10\n"
	updated, err := applyDeployAssignments(rendered, []string{"relay.price_sats=23"})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse([]byte(updated))
	if err != nil || cfg.Relay.PriceSats != 23 {
		t.Fatalf("install assignment: price=%d err=%v", cfg.Relay.PriceSats, err)
	}
	original := map[string]int{"/status": 4, "/relay/q": 99}
	prices := endpointPricesWithRelay(original, config.RelayConfig{Enabled: true, PriceSats: 23})
	if prices["/status"] != 4 || prices["/relay/q"] != 23 || original["/relay/q"] != 99 {
		t.Fatalf("endpoint prices=%v original=%v", prices, original)
	}
}
