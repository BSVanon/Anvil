package txsource

import (
	"testing"

	"github.com/BSVanon/Anvil/internal/netguard/nettest"
)

// TestTxSourceClientDialsThroughTheProxyInAllMode: the provider client every
// tx source uses reaches a source only through the proxy.
func TestTxSourceClientDialsThroughTheProxyInAllMode(t *testing.T) {
	nettest.ProveHTTP(t, "txsource", func(rawURL string) {
		resp, err := providerHTTPClientWithTimeout(0).Get(rawURL)
		if err != nil {
			t.Fatalf("tx source request through the proxy: %v", err)
		}
		_ = resp.Body.Close()
	})
}
