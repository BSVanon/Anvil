package netguard

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

// TestConfigureClosesKeptAliveConnections: a package-level client keeps a
// direct connection alive; after Configure switches to mode all, its next
// request does not reuse that connection but goes through the proxy.
func TestConfigureClosesKeptAliveConnections(t *testing.T) {
	t.Cleanup(func() { current.Store(nil) })
	var opened atomic.Int32
	backend := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	backend.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			opened.Add(1)
		}
	}
	backend.Start()
	defer backend.Close()
	addr := backend.Listener.Addr().String()
	get := func(c *http.Client) {
		t.Helper()
		resp, err := c.Get("http://" + addr + "/")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if string(body) != "ok" {
			t.Fatalf("body = %q", body)
		}
	}
	client := TrustedClient(Options{Timeout: 5 * time.Second})
	get(client)
	get(client)
	if opened.Load() != 1 {
		t.Fatalf("the backend saw %d connections before Configure, want 1 kept alive", opened.Load())
	}
	socks := newFakeSOCKS5(t, map[string]string{addr: addr})
	// Configure now refuses a change after a dial, so swap the Network the
	// way it does, to keep proving that idle connections are closed.
	swapped, err := New(socks.url(), "all")
	if err != nil {
		t.Fatal(err)
	}
	current.Store(swapped)
	closeLateBoundIdle()
	get(client)
	if got := socks.seen(); len(got) != 1 || got[0].target() != addr {
		t.Fatalf("after Configure(all) the proxy saw %+v, want the one request", got)
	}
	if opened.Load() != 2 {
		t.Fatalf("the backend saw %d connections, want a new one through the proxy", opened.Load())
	}
}

// TestLateBoundTransportsAreTrackedWeakly: every package-level transport is
// tracked, Public ones included, and one the caller drops is not kept
// alive by the tracking.
func TestLateBoundTransportsAreTrackedWeakly(t *testing.T) {
	tracked := func(target *http.Transport) bool {
		lateBound.mu.Lock()
		defer lateBound.mu.Unlock()
		for _, w := range lateBound.list {
			if w.Value() == target {
				return true
			}
		}
		return false
	}
	public := PublicTransport(Options{}).(*publicTransport).base
	if !tracked(public) || !tracked(TrustedTransport(Options{})) || !tracked(transportBase(t, PublicClient(Options{}).Transport)) {
		t.Fatal("a package-level transport is not tracked")
	}
	n, err := New("", "off")
	if err != nil {
		t.Fatal(err)
	}
	if tracked(transportBase(t, n.Transport(Trusted, Options{}))) {
		t.Fatal("a transport bound to its own Network is tracked; Configure does not change it")
	}
	collected := make(chan struct{})
	func() {
		runtime.AddCleanup(TrustedTransport(Options{}), func(ch chan struct{}) { close(ch) }, collected)
	}()
	for i := 0; i < 20; i++ {
		runtime.GC()
		select {
		case <-collected:
			closeLateBoundIdle() // compacts the list past the collected entry
			return
		case <-time.After(10 * time.Millisecond):
		}
	}
	t.Fatal("a dropped transport was kept alive by the tracking")
}
