package spv

import (
	"testing"

	"github.com/BSVanon/Anvil/internal/netguard/nettest"
)

// TestProofFetcherDialsThroughTheProxyInAllMode: the SPV proof fetcher's
// client reaches a proof provider only through the proxy.
func TestProofFetcherDialsThroughTheProxyInAllMode(t *testing.T) {
	nettest.ProveHTTP(t, "spv", func(rawURL string) {
		resp, err := NewProofFetcher(nil, nil).httpClient.Get(rawURL)
		if err != nil {
			t.Fatalf("SPV request through the proxy: %v", err)
		}
		_ = resp.Body.Close()
	})
}
