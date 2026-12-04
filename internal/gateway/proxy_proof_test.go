package gateway

import (
	"testing"

	"github.com/BSVanon/Anvil/internal/netguard/nettest"
)

// TestACMEClientDialsThroughTheProxyInAllMode: the certificate manager's
// ACME client reaches the directory only through the proxy.
func TestACMEClientDialsThroughTheProxyInAllMode(t *testing.T) {
	nettest.ProveHTTP(t, "acme", func(rawURL string) {
		m := NewACMEManager(ACMEManagerConfig{Directory: rawURL})
		resp, err := m.Client.HTTPClient.Get(rawURL)
		if err != nil {
			t.Fatalf("ACME request through the proxy: %v", err)
		}
		_ = resp.Body.Close()
	})
}
