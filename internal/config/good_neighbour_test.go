package config

import (
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config/settings"
)

func TestGoodNeighbourDefaultsAndMonitorSecrets(t *testing.T) {
	cfg, err := Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GoodNeighbour.AdvertMintsPerDay != 200 || cfg.GoodNeighbour.SendsPerHostPerMinute != 300 || cfg.GoodNeighbour.RefusalAlertPercent != 50 || cfg.Log.RepeatLimitPerMinute != 20 || cfg.Monitor.PingInterval != "10m" || cfg.Monitor.DiskFloorBytes != 1<<30 {
		t.Fatalf("unexpected defaults: %#v %#v %#v", cfg.GoodNeighbour, cfg.Log, cfg.Monitor)
	}
	keys := settings.KnownKeys(Config{})
	for _, key := range keys {
		if (key.Name == "monitor.ping_url" || key.Name == "monitor.fail_url") && !key.Secret {
			t.Fatalf("%s must be secret", key.Name)
		}
	}
	if _, err := Parse([]byte("[monitor]\nping_url = 'not-a-url'\n")); err == nil || !strings.Contains(err.Error(), "monitor.ping_url") {
		t.Fatalf("invalid monitor URL error = %v", err)
	}
	if off, err := Parse([]byte("[good_neighbour]\nrefusal_alert_percent = 0\n")); err != nil || off.GoodNeighbour.RefusalAlertPercent != 0 {
		t.Fatalf("disabled refusal alarm = %#v, %v", off, err)
	}
	if _, err := Parse([]byte("[good_neighbour]\nrefusal_alert_percent = 101\n")); err == nil || !strings.Contains(err.Error(), "refusal_alert_percent") {
		t.Fatalf("invalid refusal percentage error = %v", err)
	}
}

func TestMonitorPingIntervalHasOneMinuteFloor(t *testing.T) {
	if _, err := Parse([]byte("[monitor]\nping_interval = '1ms'\n")); err == nil || !strings.Contains(err.Error(), "monitor.ping_interval") {
		t.Fatalf("1ms interval error = %v", err)
	}
	if cfg, err := Parse([]byte("[monitor]\nping_interval = '1m'\n")); err != nil || cfg.Monitor.PingInterval != "1m" {
		t.Fatalf("1m interval = %#v, %v", cfg.Monitor, err)
	}
}
