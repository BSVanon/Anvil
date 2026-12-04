package headers_test

import (
	"testing"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/netguard/nettest"
)

// TestHeaderFallbackDialsThroughTheProxyInAllMode: the HTTP header fallback
// reaches its configured peer only through the proxy. The tip request gets a
// reply that is not a height; the proxy's record is the proof.
func TestHeaderFallbackDialsThroughTheProxyInAllMode(t *testing.T) {
	nettest.ProveHTTP(t, "headers", func(rawURL string) {
		_, _ = headers.NewHTTPHeaderSource(rawURL[:len(rawURL)-1]).Tip()
	})
}
