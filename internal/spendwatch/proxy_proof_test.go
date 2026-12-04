package spendwatch

import (
	"testing"

	"github.com/BSVanon/Anvil/internal/netguard/nettest"
)

// TestSpentWatchClientDialsThroughTheProxyInAllMode: the watcher's default
// HTTP client reaches its chain source only through the proxy.
func TestSpentWatchClientDialsThroughTheProxyInAllMode(t *testing.T) {
	nettest.ProveHTTP(t, "spentwatch", func(rawURL string) {
		resp, err := New(Config{}).woc.client.Get(rawURL)
		if err != nil {
			t.Fatalf("spent watch request through the proxy: %v", err)
		}
		_ = resp.Body.Close()
	})
}
