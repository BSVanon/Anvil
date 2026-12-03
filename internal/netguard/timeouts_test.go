package netguard

import (
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/websocket"
)

// TestZeroOptionsAreBounded: with zero Options every transport has a TLS
// handshake and a response-header timeout, a Public client has a
// whole-request timeout and a Trusted one has none; each value can be
// overridden, and Timeout and ResponseHeaderTimeout can be turned off.
func TestZeroOptionsAreBounded(t *testing.T) {
	n, err := New("", "off")
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []Kind{Trusted, Public} {
		for name, rt := range map[string]http.RoundTripper{
			"n.Transport": n.Transport(kind, Options{}), "n.Client": n.Client(kind, Options{}).Transport,
			"package-level": clientFor(&Dialer{kind: kind}).Transport,
		} {
			tr := transportBase(t, rt)
			if tr.TLSHandshakeTimeout != DefaultTLSHandshakeTimeout || tr.ResponseHeaderTimeout != DefaultResponseHeaderTimeout {
				t.Errorf("%s %s: handshake %s, headers %s", kind, name, tr.TLSHandshakeTimeout, tr.ResponseHeaderTimeout)
			}
		}
	}
	if got := n.Client(Public, Options{}).Timeout; got != DefaultPublicTimeout {
		t.Errorf("a zero-Options Public client's Timeout = %s, want %s", got, DefaultPublicTimeout)
	}
	if got := PublicClient(Options{}).Timeout; got != DefaultPublicTimeout {
		t.Errorf("PublicClient's Timeout = %s, want %s", got, DefaultPublicTimeout)
	}
	if n.Client(Trusted, Options{}).Timeout != 0 || TrustedClient(Options{}).Timeout != 0 {
		t.Error("a zero-Options Trusted client has a whole-request timeout; streams need none")
	}
	custom := Options{DialTimeout: time.Second, TLSHandshakeTimeout: 2 * time.Second, ResponseHeaderTimeout: 3 * time.Second, Timeout: 4 * time.Second}
	for _, kind := range []Kind{Trusted, Public} {
		c := n.Client(kind, custom)
		tr := transportBase(t, c.Transport)
		if c.Timeout != 4*time.Second || tr.TLSHandshakeTimeout != 2*time.Second || tr.ResponseHeaderTimeout != 3*time.Second {
			t.Errorf("%s: overrides not applied: %s %s %s", kind, c.Timeout, tr.TLSHandshakeTimeout, tr.ResponseHeaderTimeout)
		}
		off := n.Client(kind, Options{Timeout: -1, ResponseHeaderTimeout: -1})
		if off.Timeout != 0 || transportBase(t, off.Transport).ResponseHeaderTimeout != 0 {
			t.Errorf("%s: a negative Timeout or ResponseHeaderTimeout is not 'no limit'", kind)
		}
	}
	if (Options{DialTimeout: -1}).dialTimeout() != DefaultDialTimeout || (Options{TLSHandshakeTimeout: -1}).tlsHandshakeTimeout() != DefaultTLSHandshakeTimeout {
		t.Error("a negative DialTimeout or TLSHandshakeTimeout must fall back to the default")
	}
}

func transportBase(t *testing.T, rt http.RoundTripper) *http.Transport {
	t.Helper()
	switch tr := rt.(type) {
	case *http.Transport:
		return tr
	case *publicTransport:
		return tr.base
	}
	t.Fatalf("unexpected transport %T", rt)
	return nil
}

// silentListener accepts connections, reads what arrives and never writes.
func silentListener(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
			go func() { _, _ = io.Copy(io.Discard, c) }()
		}
	}()
	return ln
}

// stalledDialers returns a Trusted and a Public Dialer, with short
// timeouts, that both reach addr's listener: the Public one as
// stall.example.com at a public address.
func stalledDialers(t *testing.T, addr string, opts Options) (map[Kind]*Dialer, map[Kind]string) {
	t.Helper()
	_, port, _ := net.SplitHostPort(addr)
	resolver := newStubResolver()
	resolver.set("stall.example.com", addrs("93.184.216.34"))
	direct := &directRecorder{routes: map[string]string{"93.184.216.34:" + port: addr, addr: addr}}
	n := testNetwork(t, "", "off", resolver, direct)
	return map[Kind]*Dialer{Trusted: n.Dialer(Trusted, opts), Public: n.Dialer(Public, opts)},
		map[Kind]string{Trusted: addr, Public: net.JoinHostPort("stall.example.com", port)}
}

// within runs f in the background and fails unless it returns an error of
// class timeout before limit.
func within(t *testing.T, what string, limit time.Duration, f func() error) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- f() }()
	select {
	case err := <-done:
		if err == nil {
			t.Errorf("%s: no error from a peer that never answers", what)
		} else if ErrorClass(err) != ClassTimeout {
			t.Errorf("%s: class %q, want %q (%v)", what, ErrorClass(err), ClassTimeout, err)
		}
	case <-time.After(limit):
		t.Errorf("%s: still blocked after %s", what, limit)
	}
}

// TestHandshakesAreBoundedWithoutACtxDeadline: a listener that accepts and
// never answers holds neither a TLS handshake nor a WebSocket open past
// DialTimeout plus TLSHandshakeTimeout, for both kinds, with a context that
// has no deadline.
func TestHandshakesAreBoundedWithoutACtxDeadline(t *testing.T) {
	ln := silentListener(t)
	opts := Options{DialTimeout: 300 * time.Millisecond, TLSHandshakeTimeout: 300 * time.Millisecond}
	dialers, targets := stalledDialers(t, ln.Addr().String(), opts)
	ctx := context.Background()
	for _, kind := range []Kind{Trusted, Public} {
		d, target := dialers[kind], targets[kind]
		within(t, kind.String()+" DialTLSContext", 3*time.Second, func() error {
			_, err := d.DialTLSContext(ctx, "tcp", target, nil)
			return err
		})
		for _, scheme := range []string{"ws", "wss"} {
			if kind == Public && scheme == "ws" {
				continue // refused before any dial
			}
			cfg, err := websocket.NewConfig(scheme+"://"+target+"/", "http://localhost")
			if err != nil {
				t.Fatal(err)
			}
			within(t, kind.String()+" DialWebsocket "+scheme, 3*time.Second, func() error {
				_, err := d.DialWebsocket(ctx, cfg)
				return err
			})
		}
	}
}

// TestServerThatNeverSendsHeadersIsBounded: a server that takes the request
// and never sends headers fails the request within ResponseHeaderTimeout,
// for both kinds, with no whole-request Timeout set.
func TestServerThatNeverSendsHeadersIsBounded(t *testing.T) {
	ln := silentListener(t)
	opts := Options{ResponseHeaderTimeout: 300 * time.Millisecond, Timeout: -1}
	trusted := testNetwork(t, "", "off", newStubResolver(), &directRecorder{routes: map[string]string{ln.Addr().String(): ln.Addr().String()}})
	within(t, "Trusted http", 3*time.Second, func() error {
		resp, err := trusted.Client(Trusted, opts).Get("http://" + ln.Addr().String() + "/")
		if err == nil {
			_ = resp.Body.Close()
		}
		return err
	})

	release := make(chan struct{})
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) }) // runs first, so Close does not wait on the handler
	_, port, _ := net.SplitHostPort(server.Listener.Addr().String())
	resolver := newStubResolver()
	resolver.set("slow.example.com", addrs("93.184.216.34"))
	public := testNetwork(t, "", "off", resolver, &directRecorder{routes: map[string]string{"93.184.216.34:" + port: server.Listener.Addr().String()}})
	opts.TLSConfig = server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	within(t, "Public https", 3*time.Second, func() error {
		resp, err := public.Client(Public, opts).Get("https://slow.example.com:" + port + "/")
		if err == nil {
			_ = resp.Body.Close()
		}
		return err
	})
	// The WebSocket opening handshake over TLS is bounded the same way.
	cfg, err := websocket.NewConfig("wss://slow.example.com:"+port+"/", "http://localhost")
	if err != nil {
		t.Fatal(err)
	}
	cfg.TlsConfig = opts.TLSConfig
	wsOpts := Options{DialTimeout: 300 * time.Millisecond, TLSHandshakeTimeout: 300 * time.Millisecond}
	within(t, "Public wss upgrade", 3*time.Second, func() error {
		_, err := public.Dialer(Public, wsOpts).DialWebsocket(context.Background(), cfg)
		return err
	})
}
