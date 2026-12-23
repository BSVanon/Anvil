package main

import (
	"net/http"
	"testing"

	"github.com/BSVanon/Anvil/internal/netguard"
)

// The client under the named peers' BRC-31 fetch bounds every exchange, so a
// peer that stalls or trickles a reply cannot hold a run to its time limit.
func TestMemberGASPClientBoundsEveryExchange(t *testing.T) {
	client := newMemberGASPHTTPClient(http.DefaultTransport)
	if client.Timeout != netguard.GASPReadMax {
		t.Fatalf("client timeout = %v, want %v", client.Timeout, netguard.GASPReadMax)
	}
	if _, ok := client.Transport.(memberGASPResponseCapTransport); !ok {
		t.Fatalf("client transport is %T, want the reply-capping transport", client.Transport)
	}
}
