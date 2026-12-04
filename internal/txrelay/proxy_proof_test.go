package txrelay

import (
	"testing"

	"github.com/BSVanon/Anvil/internal/netguard/nettest"
)

// TestARCClientDialsThroughTheProxyInAllMode: the broadcaster walk's HTTP
// client reaches an operator-configured broadcaster only through the proxy.
func TestARCClientDialsThroughTheProxyInAllMode(t *testing.T) {
	nettest.ProveHTTP(t, "arc", func(rawURL string) {
		resp, err := NewARCClient(rawURL, "").client.Get(rawURL)
		if err != nil {
			t.Fatalf("ARC request through the proxy: %v", err)
		}
		_ = resp.Body.Close()
	})
}
