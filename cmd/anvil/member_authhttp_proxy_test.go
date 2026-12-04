package main

import (
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/netguard/nettest"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

// TestMemberAuthFallbackUsesDefaultNetguardTransport proves go-sdk authhttp's
// plain-client fallback after a non-2xx handshake still uses the all-mode
// proxy. A request reaching directServer is a direct-dial leak.
func TestMemberAuthFallbackUsesDefaultNetguardTransport(t *testing.T) {
	oldClientTransport, oldDefaultTransport := http.DefaultClient.Transport, http.DefaultTransport
	netguard.Install()
	t.Cleanup(func() {
		http.DefaultClient.Transport = oldClientTransport
		http.DefaultTransport = oldDefaultTransport
	})

	var throughProxy, direct atomic.Int32
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		throughProxy.Add(1)
		http.Error(w, "bad gateway", http.StatusBadGateway)
	}))
	t.Cleanup(proxyServer.Close)
	directServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		direct.Add(1)
		_, _ = w.Write([]byte("{}"))
	}))
	t.Cleanup(directServer.Close)
	_, port, err := net.SplitHostPort(directServer.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	target := "localhost:" + port
	proxy := nettest.UseAllMode(t, map[string]string{target: proxyServer.Listener.Addr().String()})
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	client := newBRC31HTTPClient(sdkwallet.NewTestWallet(t, key), slog.Default())
	req, err := http.NewRequest(http.MethodPost, "http://"+target+"/requestSyncResponse", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, _ := client.Do(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if direct.Load() != 0 || throughProxy.Load() < 2 || !proxy.Saw(target) {
		t.Fatalf("direct=%d throughProxy=%d proxySeen=%v; want handshake and fallback through proxy", direct.Load(), throughProxy.Load(), proxy.Seen())
	}
}
