package netguard

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"golang.org/x/net/websocket"
)

// TestAllModeSendsNamesToTheProxy: in mode all, every dial of either kind
// reaches the proxy with the host name as given (address type 3, socks5h);
// nothing is resolved locally and nothing is dialed direct. A literal
// public address goes as an address.
func TestAllModeSendsNamesToTheProxy(t *testing.T) {
	socks := newFakeSOCKS5(t, nil)
	resolver := newStubResolver()
	resolver.set("api.example.com", addrs("93.184.216.34"))
	direct := &directRecorder{}
	n := testNetwork(t, socks.url(), "all", resolver, direct)
	_, _ = n.Dialer(Trusted, Options{}).DialContext(context.Background(), "tcp", "seed.example.com:8333")
	_, _ = n.Dialer(Public, Options{}).DialContext(context.Background(), "tcp", "api.example.com:443")
	_, _ = n.Dialer(Trusted, Options{}).DialContext(context.Background(), "tcp", "lan-peer.internal:9333")
	_, _ = n.Dialer(Public, Options{}).DialContext(context.Background(), "tcp", "abcdefghijklmnop.onion:443")
	_, _ = n.Dialer(Public, Options{}).DialContext(context.Background(), "tcp", "8.8.8.8:443")
	want := []socksRequest{
		{3, "seed.example.com", 8333}, {3, "api.example.com", 443}, {3, "lan-peer.internal", 9333},
		{3, "abcdefghijklmnop.onion", 443}, {1, "8.8.8.8", 443},
	}
	seen := socks.seen()
	if len(seen) != len(want) {
		t.Fatalf("the proxy saw %+v, want %+v", seen, want)
	}
	for i := range want {
		if seen[i] != want[i] {
			t.Errorf("request %d = %+v, want %+v", i, seen[i], want[i])
		}
	}
	if resolver.total() != 0 {
		t.Fatal("mode all resolved a name locally")
	}
	if got := direct.seen(); len(got) != 0 {
		t.Fatalf("mode all dialed direct: %v", got)
	}
}

// TestPublicThroughProxyStillRefusesLocalNames: with a proxy, a Public
// client still refuses literal non-public addresses, localhost and numeric
// names before the proxy sees them.
func TestPublicThroughProxyStillRefusesLocalNames(t *testing.T) {
	socks := newFakeSOCKS5(t, nil)
	n := testNetwork(t, socks.url(), "all", newStubResolver(), &directRecorder{})
	for _, address := range []string{"localhost:80", "svc.localhost:80", "127.1:80", "0x7f.1:80", "[::1]:80", "10.1.2.3:443", "[::ffff:192.168.0.1]:443"} {
		if _, err := n.Dialer(Public, Options{}).DialContext(context.Background(), "tcp", address); !errors.Is(err, ErrRefused) {
			t.Errorf("%s: want ErrRefused, got %v", address, err)
		}
	}
	if got := socks.seen(); len(got) != 0 {
		t.Fatalf("refused names reached the proxy: %+v", got)
	}
}

// TestAllModeDeadProxyFailsEveryDial: with the proxy down, every way out
// fails -- raw, TLS and WebSocket dials and both HTTP clients, to names,
// .onion hosts and addresses -- and nothing is resolved or dialed direct.
func TestAllModeDeadProxyFailsEveryDial(t *testing.T) {
	resolver := newStubResolver()
	resolver.set("api.example.com", addrs("93.184.216.34"))
	direct := &directRecorder{routes: map[string]string{}}
	n := testNetwork(t, deadProxyURL(t), "all", resolver, direct)
	opts := Options{DialTimeout: 2 * time.Second, Timeout: 5 * time.Second}
	ctx := context.Background()
	// A Public client refuses plaintext before dialing, so it is tried
	// with https and wss only: those reach the dead proxy.
	wsURL := map[Kind]string{Trusted: "ws://api.example.com/mesh", Public: "wss://api.example.com/mesh"}
	urls := map[Kind][]string{
		Trusted: {"http://api.example.com/", "https://api.example.com/", "http://abcdefghijklmnop.onion/"},
		Public:  {"https://api.example.com/", "https://abcdefghijklmnop.onion/"},
	}
	for _, kind := range []Kind{Trusted, Public} {
		d := n.Dialer(kind, opts)
		for _, address := range []string{"api.example.com:443", "abcdefghijklmnop.onion:80", "8.8.8.8:443"} {
			if c, err := d.DialContext(ctx, "tcp", address); err == nil {
				_ = c.Close()
				t.Errorf("%s DialContext %s succeeded through a dead proxy", kind, address)
			}
			if c, err := d.Dial("tcp", address); err == nil {
				_ = c.Close()
				t.Errorf("%s Dial %s succeeded through a dead proxy", kind, address)
			}
			if c, err := d.DialTLSContext(ctx, "tcp", address, nil); err == nil {
				_ = c.Close()
				t.Errorf("%s DialTLSContext %s succeeded through a dead proxy", kind, address)
			}
		}
		cfg, err := websocket.NewConfig(wsURL[kind], "http://localhost")
		if err != nil {
			t.Fatal(err)
		}
		if ws, err := d.DialWebsocket(ctx, cfg); err == nil {
			_ = ws.Close()
			t.Errorf("%s DialWebsocket succeeded through a dead proxy", kind)
		} else if ErrorClass(err) != ClassProxyUnreachable {
			t.Errorf("%s DialWebsocket through a dead proxy: class %q, want %q (%v)", kind, ErrorClass(err), ClassProxyUnreachable, err)
		}
		client := n.Client(kind, opts)
		for _, u := range urls[kind] {
			if resp, err := client.Get(u); err == nil {
				_ = resp.Body.Close()
				t.Errorf("%s client GET %s succeeded through a dead proxy", kind, u)
			} else if ErrorClass(err) != ClassProxyUnreachable {
				t.Errorf("%s client GET %s: class %q, want %q (%v)", kind, u, ErrorClass(err), ClassProxyUnreachable, err)
			}
		}
	}
	if resolver.total() != 0 {
		t.Fatal("a name was resolved locally while the proxy was down")
	}
	if got := direct.seen(); len(got) != 0 {
		t.Fatalf("mode all fell back to direct dials: %v", got)
	}
}

// TestHTTPAndWebsocketThroughTheProxy carries an HTTP request and a
// WebSocket session end to end through the fake proxy in mode all, for
// both kinds (Trusted over plaintext, Public over TLS, its only option),
// and checks the proxy saw only names.
func TestHTTPAndWebsocketThroughTheProxy(t *testing.T) {
	hello := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "hello "+r.Host)
	})
	echoHandler := websocket.Handler(func(ws *websocket.Conn) { _, _ = io.Copy(ws, ws) })
	web, webTLS := httptest.NewServer(hello), httptest.NewTLSServer(hello)
	echo, echoTLS := httptest.NewServer(echoHandler), httptest.NewTLSServer(echoHandler)
	for _, s := range []*httptest.Server{web, webTLS, echo, echoTLS} {
		defer s.Close()
	}
	socks := newFakeSOCKS5(t, map[string]string{
		"svc.example.com:80": web.Listener.Addr().String(), "svc.example.com:443": webTLS.Listener.Addr().String(),
		"mesh.example.com:80": echo.Listener.Addr().String(), "mesh.example.com:443": echoTLS.Listener.Addr().String(),
	})
	n := testNetwork(t, socks.url(), "all", newStubResolver(), &directRecorder{})
	scheme := map[Kind]string{Trusted: "http", Public: "https"}
	wsScheme := map[Kind]string{Trusted: "ws", Public: "wss"}
	tlsConfig := webTLS.Client().Transport.(*http.Transport).TLSClientConfig.Clone() // both TLS servers share the test certificate

	for _, kind := range []Kind{Trusted, Public} {
		client := n.Client(kind, Options{Timeout: 5 * time.Second, TLSConfig: tlsConfig})
		resp, err := client.Get(scheme[kind] + "://svc.example.com/")
		if err != nil {
			t.Fatalf("%s GET through the proxy: %v", kind, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if string(body) != "hello svc.example.com" {
			t.Fatalf("%s body = %q", kind, body)
		}

		cfg, err := websocket.NewConfig(wsScheme[kind]+"://mesh.example.com/", "http://localhost")
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		ws, err := n.Dialer(kind, Options{TLSConfig: tlsConfig}).DialWebsocket(ctx, cfg)
		cancel()
		if err != nil {
			t.Fatalf("%s websocket through the proxy: %v", kind, err)
		}
		if _, err := ws.Write([]byte("ping")); err != nil {
			t.Fatal(err)
		}
		reply := make([]byte, 4)
		if _, err := io.ReadFull(ws, reply); err != nil || string(reply) != "ping" {
			t.Fatalf("%s echo = %q, %v", kind, reply, err)
		}
		_ = ws.Close()
	}
	for _, r := range socks.seen() {
		if r.atyp != 3 {
			t.Fatalf("the proxy saw an address, not a name: %+v", r)
		}
	}
	if len(socks.seen()) != 4 {
		t.Fatalf("the proxy saw %+v, want four connections", socks.seen())
	}

	// The scheme matches in any case: a hand-built URL may carry "WS".
	upper, _ := websocket.NewConfig("ws://mesh.example.com/", "http://localhost")
	upper.Location.Scheme = "WS"
	ws, err := n.Dialer(Trusted, Options{}).DialWebsocket(context.Background(), upper)
	if err != nil {
		t.Fatalf("a Trusted WS:// dial: %v", err)
	}
	_ = ws.Close()

	// A Public dialer refuses ws:// before dialing, and a Public client
	// refuses http://, whatever the scheme's case.
	before := len(socks.seen())
	for _, raw := range []string{"ws://mesh.example.com/", "WS://mesh.example.com/"} {
		cfg, _ := websocket.NewConfig(raw, "http://localhost")
		if _, err := n.Dialer(Public, Options{}).DialWebsocket(context.Background(), cfg); !errors.Is(err, ErrRefused) {
			t.Fatalf("a Public %s dial: want ErrRefused, got %v", raw, err)
		}
	}
	if _, err := n.Client(Public, Options{}).Get("http://svc.example.com/"); !errors.Is(err, ErrRefused) {
		t.Fatalf("a Public http:// GET: want ErrRefused, got %v", err)
	}
	if len(socks.seen()) != before {
		t.Fatal("a refused plaintext request reached the proxy")
	}
}

func TestProbeProxy(t *testing.T) {
	socks := newFakeSOCKS5(t, nil)
	if err := ProbeProxy(context.Background(), socks.url(), time.Second); err != nil {
		t.Fatalf("a live proxy: %v", err)
	}
	if len(socks.seen()) != 0 {
		t.Fatal("the probe asked the proxy to connect somewhere")
	}
	if err := ProbeProxy(context.Background(), deadProxyURL(t), time.Second); !errors.Is(err, ErrProxyNotAnswering) {
		t.Fatalf("a dead proxy: want ErrProxyNotAnswering, got %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err == nil {
			_, _ = io.WriteString(c, "HTTP/1.1 400 Bad Request\r\n\r\n")
			_ = c.Close()
		}
	}()
	if err := ProbeProxy(context.Background(), "socks5h://"+ln.Addr().String(), time.Second); !errors.Is(err, ErrProxyNotAnswering) {
		t.Fatalf("a non-SOCKS listener: want ErrProxyNotAnswering, got %v", err)
	}
	if err := ProbeProxy(context.Background(), "", time.Second); err == nil {
		t.Fatal("an empty proxy URL probed fine")
	}
}
