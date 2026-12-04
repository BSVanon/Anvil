package main

import (
	"log/slog"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/netguard/nettest"
	"github.com/BSVanon/Anvil/internal/spendwatch"
)

// TestUpdateCheckClientDialsThroughTheProxyInAllMode: the client the update
// check, the release metadata fetch and the doctor's latest-release probe
// use reaches the release source only through the proxy.
func TestUpdateCheckClientDialsThroughTheProxyInAllMode(t *testing.T) {
	nettest.ProveHTTP(t, "update", func(rawURL string) {
		resp, err := newUpgradeMetadataHTTPClient().Get(rawURL)
		if err != nil {
			t.Fatalf("update request through the proxy: %v", err)
		}
		_ = resp.Body.Close()
	})
}

// TestTrackingSpentWatchDialsThroughTheProxyInAllMode exercises the exact
// client installed by startTracking, not spendwatch's package default.
func TestTrackingSpentWatchDialsThroughTheProxyInAllMode(t *testing.T) {
	cfg, err := config.Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	nettest.ProveHTTP(t, "tracking-spentwatch", func(rawURL string) {
		opts := trackingSpendWatchConfig(cfg, slog.Default(), spendwatch.Config{})
		resp, requestErr := opts.HTTPClient.Get(rawURL)
		if requestErr != nil {
			t.Fatalf("tracking spend watch request through the proxy: %v", requestErr)
		}
		_ = resp.Body.Close()
	})
}
