package p2p_test

import (
	"io"
	"log/slog"
	"net"
	"testing"

	"github.com/libsv/go-p2p/wire"

	"github.com/BSVanon/Anvil/internal/netguard/nettest"
	"github.com/BSVanon/Anvil/internal/p2p"
)

// TestP2PDialsThroughTheProxyInAllMode: a P2P peer connection reaches the
// peer only through the proxy. The peer here closes at once, so the
// handshake fails; the proxy's record of the CONNECT is the proof.
func TestP2PDialsThroughTheProxyInAllMode(t *testing.T) {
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
	proxy := nettest.UseAllMode(t, map[string]string{"p2p.proxytest:8333": ln.Addr().String()})
	_, _ = p2p.Connect("p2p.proxytest:8333", wire.MainNet, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if !proxy.Await("p2p.proxytest:8333") {
		t.Fatalf("the proxy never received the P2P CONNECT (saw %v)", proxy.Seen())
	}
}
