package netguard_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/BSVanon/Anvil/internal/netguard/nettest"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
)

// TestGASPClientDialsThroughTheProxyInAllMode: the overlay library's GASP
// and lookup calls go out on http.DefaultClient; the installed guard sits on
// a Trusted transport, so those calls reach the peer only through the proxy.
// (TestMain runs Install.)
func TestGASPClientDialsThroughTheProxyInAllMode(t *testing.T) {
	nettest.ProveHTTP(t, "gasp", func(rawURL string) {
		remote := engine.NewOverlayGASPRemote(rawURL, "tm_proxy_proof", http.DefaultClient, 8)
		_, _ = remote.GetInitialResponse(context.Background(), &gasp.InitialRequest{Version: 1})
	})
}
