package config

import "testing"

func TestRelayDefaults(t *testing.T) {
	cfg, err := Parse([]byte(""))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Relay != defaultRelayConfig() {
		t.Fatalf("defaults = %+v", cfg.Relay)
	}
	if !cfg.Relay.Enabled || cfg.Relay.MaxBodyBytes != 1<<20 || cfg.Relay.PerOwnerPerMinute != 60 || cfg.Relay.MaxInFlight != 64 {
		t.Fatalf("defaults = %+v", cfg.Relay)
	}
}

func TestRelaySettingsAndBounds(t *testing.T) {
	cfg, err := Parse([]byte("[relay]\nenabled = false\nmax_body_bytes = 2048\nper_owner_per_minute = 5\nmax_in_flight = 9\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Relay.Enabled || cfg.Relay.MaxBodyBytes != 2048 || cfg.Relay.PerOwnerPerMinute != 5 || cfg.Relay.MaxInFlight != 9 {
		t.Fatalf("parsed = %+v", cfg.Relay)
	}
	for _, bad := range []string{
		"max_body_bytes = 0",
		"max_body_bytes = 1048577",
		"per_owner_per_minute = 0",
		"per_owner_per_minute = 6001",
		"max_in_flight = 0",
		"max_in_flight = 100001",
	} {
		if _, err := Parse([]byte("[relay]\n" + bad + "\n")); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}
