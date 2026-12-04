package gossip

import (
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
)

func TestExchangeDialErrorDoesNotExposeEndpoint(t *testing.T) {
	netguard.ResetForTest(t)
	if err := netguard.Configure("", "off"); err != nil {
		t.Fatal(err)
	}
	const endpoint = "ws://127.0.0.1:8333/mesh"
	_, err := newWSTransportAdapter(endpoint, time.Second, true)
	if err == nil {
		t.Fatal("exchange dial unexpectedly succeeded")
	}
	if text := err.Error(); strings.Contains(text, endpoint) || strings.Contains(text, "127.0.0.1") {
		t.Fatalf("exchange dial error exposed its endpoint: %q", text)
	}
}
