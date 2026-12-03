package gossip

import (
	"testing"

	"github.com/BSVanon/Anvil/internal/logaddr"
)

func TestInboundPeerEndpointFollowsLogSetting(t *testing.T) {
	t.Cleanup(func() { logaddr.SetMode(logaddr.Off) })
	in := &MeshPeer{Direction: "inbound", Endpoint: "203.0.113.9:51234"}
	out := &MeshPeer{Direction: "outbound", Endpoint: "wss://seed.example/ws"}

	logaddr.SetMode(logaddr.Off)
	if a := peerEndpointLogArgs(in); a != nil {
		t.Fatalf("inbound endpoint logged by default: %v", a)
	}
	if a := peerEndpointLogArgs(out); len(a) != 2 {
		t.Fatalf("outbound endpoint should stay: %v", a)
	}
	logaddr.SetMode(logaddr.Prefix)
	if a := peerEndpointLogArgs(in); len(a) != 2 || a[1] != "203.0.113.0/24" {
		t.Fatalf("prefix args = %v", a)
	}
}
