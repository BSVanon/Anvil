package gossip

import (
	"net"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard/nettest"
)

// TestMeshDialsThroughTheProxyInAllMode: a mesh seed or peer connection
// reaches the peer only through the proxy, as a hostname. The listener
// behind the proxy is not a WebSocket server, so the upgrade fails; the
// proxy's record of the CONNECT is the proof.
func TestMeshDialsThroughTheProxyInAllMode(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	proxy := nettest.UseAllMode(t, map[string]string{"mesh.proxytest:8333": ln.Addr().String()})
	_, _ = newWSTransportAdapter("ws://mesh.proxytest:8333", 3*time.Second, true)
	if !proxy.Await("mesh.proxytest:8333") {
		t.Fatalf("the proxy never received the mesh CONNECT (saw %v)", proxy.Seen())
	}
}
