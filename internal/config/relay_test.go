package config

import (
	"reflect"
	"testing"
)

func TestRelayDefaults(t *testing.T) {
	cfg, err := Parse([]byte(""))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cfg.Relay, defaultRelayConfig()) {
		t.Fatalf("defaults = %+v", cfg.Relay)
	}
	if !cfg.Relay.Enabled || cfg.Relay.PriceSats != 10 || cfg.Relay.MaxBodyBytes != 1<<20 || cfg.Relay.PerOwnerPerMinute != 60 || cfg.Relay.MaxInFlight != 64 ||
		cfg.Relay.FreePerAddressPerHour != 120 || cfg.Relay.FreePerIdentityPerHour != 120 || cfg.Relay.FreeNodePerHour != 3600 || cfg.Relay.PerHostPerMinute != 300 || cfg.Relay.Allow != "operator" || len(cfg.Relay.AllowedIdentities) != 0 {
		t.Fatalf("defaults = %+v", cfg.Relay)
	}
}

func TestRelaySettingsAndBounds(t *testing.T) {
	cfg, err := Parse([]byte("[relay]\nenabled = false\nprice_sats = 6\nmax_body_bytes = 2048\nper_owner_per_minute = 5\nmax_in_flight = 9\nfree_per_address_per_hour = 7\nfree_per_identity_per_hour = 8\nfree_node_per_hour = 9\nper_host_per_minute = 10\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Relay.Enabled || cfg.Relay.PriceSats != 6 || cfg.Relay.MaxBodyBytes != 2048 || cfg.Relay.PerOwnerPerMinute != 5 || cfg.Relay.MaxInFlight != 9 ||
		cfg.Relay.FreePerAddressPerHour != 7 || cfg.Relay.FreePerIdentityPerHour != 8 || cfg.Relay.FreeNodePerHour != 9 || cfg.Relay.PerHostPerMinute != 10 {
		t.Fatalf("parsed = %+v", cfg.Relay)
	}
	for _, bad := range []string{
		"price_sats = 0",
		"max_body_bytes = 0",
		"max_body_bytes = 1048577",
		"per_owner_per_minute = 0",
		"per_owner_per_minute = 6001",
		"max_in_flight = 0",
		"max_in_flight = 100001",
		"free_per_address_per_hour = 0",
		"free_per_identity_per_hour = 1000001",
		"free_node_per_hour = 0",
		"per_host_per_minute = 1000001",
	} {
		if _, err := Parse([]byte("[relay]\n" + bad + "\n")); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}
