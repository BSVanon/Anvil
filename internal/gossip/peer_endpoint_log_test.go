package gossip

import (
	"testing"

	"github.com/BSVanon/Anvil/internal/logaddr"
)

func TestInboundPeerEndpointFollowsLogSetting(t *testing.T) {
	t.Cleanup(func() { logaddr.SetMode(logaddr.Off) })
	in := &MeshPeer{Direction: "inbound", Endpoint: "203.0.113.9:51234"}
	out := &MeshPeer{Direction: "outbound", Endpoint: "198.51.100.5:51234"}

	logaddr.SetMode(logaddr.Off)
	if a := peerEndpointLogArgs(in); a != nil {
		t.Fatalf("inbound endpoint logged by default: %v", a)
	}
	if a := peerEndpointLogArgs(out); a != nil {
		t.Fatalf("outbound endpoint logged by default: %v", a)
	}
	logaddr.SetMode(logaddr.Prefix)
	if a := peerEndpointLogArgs(in); len(a) != 2 || a[1] != "203.0.113.0/24" {
		t.Fatalf("prefix args = %v", a)
	}
	if a := peerEndpointLogArgs(out); len(a) != 2 || a[1] != "198.51.100.0/24" {
		t.Fatalf("outbound prefix args = %v", a)
	}
}
