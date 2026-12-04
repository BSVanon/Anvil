package netguard

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// publicTLSFixture is an https server reached, by a Public client, as
// public.example.com (and other.example.com) at the public address
// 93.184.216.34: the stub resolver answers that, and the direct recorder
// connects it to the loopback test server. internal.example.com resolves
// to a private address. The httptest certificate covers *.example.com.
type publicTLSFixture struct {
	server   *httptest.Server
	port     string
	resolver *stubResolver
	direct   *directRecorder
	secret   atomic.Int32 // requests that reached /secret
}

func newPublicTLSFixture(t *testing.T) *publicTLSFixture {
	t.Helper()
	f := &publicTLSFixture{}
	mux := http.NewServeMux()
	mux.HandleFunc("/ok", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })
	mux.HandleFunc("/secret", func(w http.ResponseWriter, _ *http.Request) {
		f.secret.Add(1)
		_, _ = io.WriteString(w, "secret")
	})
	mux.HandleFunc("/to", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, r.URL.Query().Get("u"), http.StatusFound)
	})
	f.server = httptest.NewUnstartedServer(mux)
	f.server.Config.ErrorLog = log.New(io.Discard, "", 0) // a refused certificate is expected
	f.server.StartTLS()
	t.Cleanup(f.server.Close)
	_, f.port, _ = net.SplitHostPort(f.server.Listener.Addr().String())
	f.resolver = newStubResolver()
	f.resolver.set("public.example.com", addrs("93.184.216.34"))
	f.resolver.set("other.example.com", addrs("93.184.216.34"))
	f.resolver.set("internal.example.com", addrs("192.168.10.20"))
	f.direct = &directRecorder{routes: map[string]string{
		"93.184.216.34:" + f.port: f.server.Listener.Addr().String(),
		"127.0.0.1:" + f.port:     f.server.Listener.Addr().String(),
		"192.168.10.20:" + f.port: f.server.Listener.Addr().String(),
	}}
	return f
}

func (f *publicTLSFixture) client(t *testing.T) *http.Client {
	n := testNetwork(t, "", "off", f.resolver, f.direct)
	return n.Client(Public, Options{Timeout: 5 * time.Second, TLSConfig: f.tlsConfig()})
}

func (f *publicTLSFixture) tlsConfig() *tls.Config {
	return f.server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
}

func (f *publicTLSFixture) url(host, path string) string {
	return "https://" + net.JoinHostPort(host, f.port) + path
}

// TestPublicClientRefusesRedirectsToRefusedDestinations: a Public client
// follows a redirect to another public https URL, and refuses one to a
// loopback address, to a name that resolves to a private address, and to
// plain http. The refused targets are never reached.
func TestPublicClientRefusesRedirectsToRefusedDestinations(t *testing.T) {
	f := newPublicTLSFixture(t)
	client := f.client(t)

	resp, err := client.Get(f.url("public.example.com", "/to?u=") + f.url("other.example.com", "/ok"))
	if err != nil {
		t.Fatalf("a redirect to a public https URL: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "ok" {
		t.Fatalf("body = %q", body)
	}

	for _, target := range []string{
		f.url("127.0.0.1", "/secret"),
		f.url("::ffff:127.0.0.1", "/secret"),
		f.url("localhost", "/secret"),
		f.url("internal.example.com", "/secret"),
		"http://" + net.JoinHostPort("public.example.com", f.port) + "/secret",
	} {
		resp, err := client.Get(f.url("public.example.com", "/to?u=") + target)
		if err == nil {
			_ = resp.Body.Close()
			t.Errorf("a redirect to %s was followed", target)
			continue
		}
		if !errors.Is(err, ErrRefused) {
			t.Errorf("a redirect to %s: want ErrRefused, got %v", target, err)
		}
	}
	if f.secret.Load() != 0 {
		t.Fatal("a refused redirect target was reached")
	}
	for _, dialed := range f.direct.seen() {
		if dialed != "93.184.216.34:"+f.port {
			t.Fatalf("dialed %s; only the checked public address may be dialed", dialed)
		}
	}
}

// TestPublicTransportHoldsWithoutCheckRedirect: a caller that replaces the
// Public client's CheckRedirect still cannot reach a refused destination;
// the transport checks every hop and the dialer every address.
func TestPublicTransportHoldsWithoutCheckRedirect(t *testing.T) {
	f := newPublicTLSFixture(t)
	client := f.client(t)
	client.CheckRedirect = nil
	for _, target := range []string{f.url("127.0.0.1", "/secret"), f.url("internal.example.com", "/secret"),
		"http://" + net.JoinHostPort("public.example.com", f.port) + "/secret"} {
		resp, err := client.Get(f.url("public.example.com", "/to?u=") + target)
		if err == nil {
			_ = resp.Body.Close()
			t.Errorf("a redirect to %s was followed", target)
		} else if !errors.Is(err, ErrRefused) {
			t.Errorf("a redirect to %s: want ErrRefused, got %v", target, err)
		}
	}
	if f.secret.Load() != 0 {
		t.Fatal("a refused redirect target was reached")
	}
}

// TestPublicClientHTTPSOnlyByDefault: a Public client has no plaintext
// option; the first request to an http:// URL is refused before any dial.
func TestPublicClientHTTPSOnlyByDefault(t *testing.T) {
	f := newPublicTLSFixture(t)
	before := len(f.direct.seen())
	resp, err := f.client(t).Get("http://public.example.com:" + f.port + "/ok")
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("a Public client fetched plain http")
	}
	if !errors.Is(err, ErrRefused) {
		t.Fatalf("want ErrRefused, got %v", err)
	}
	if len(f.direct.seen()) != before {
		t.Fatal("a refused http:// request was dialed")
	}
}

// TestPublicDialTLSUsesTheHostName: DialTLSContext verifies the server's
// certificate for the host name while connecting to the checked address.
func TestPublicDialTLSUsesTheHostName(t *testing.T) {
	f := newPublicTLSFixture(t)
	n := testNetwork(t, "", "off", f.resolver, f.direct)
	tlsConfig := f.server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	conn, err := n.Dialer(Public, Options{TLSConfig: tlsConfig}).DialTLSContext(context.Background(), "tcp", net.JoinHostPort("public.example.com", f.port), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if got := conn.ConnectionState().ServerName; got != "public.example.com" {
		t.Fatalf("server name = %q", got)
	}
	bad := tlsConfig.Clone()
	bad.ServerName = "not-in-the-certificate.test"
	if c, err := n.Dialer(Public, Options{}).DialTLSContext(context.Background(), "tcp", net.JoinHostPort("public.example.com", f.port), bad); err == nil {
		_ = c.Close()
		t.Fatal("a certificate for another name was accepted")
	}
}

// TestTrustedClientReachesLoopback: a Trusted client keeps reaching
// operator-configured local endpoints, and no transport netguard builds
// takes an HTTP proxy from the environment.
func TestTrustedClientReachesLoopback(t *testing.T) {
	// These variables alone prove little: Go reads the environment proxy
	// once per process and never uses it for a loopback URL. The proof is
	// the structural check below that every transport's Proxy is nil.
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("http_proxy", "http://127.0.0.1:1")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "local") }))
	defer server.Close()
	n, err := New("", "off")
	if err != nil {
		t.Fatal(err)
	}
	resp, err := n.Client(Trusted, Options{Timeout: 5 * time.Second}).Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "local" {
		t.Fatalf("body = %q", body)
	}
	if TrustedTransport(Options{}).Proxy != nil {
		t.Fatal("the Trusted transport takes a proxy from the environment")
	}
	if _, ok := n.Transport(Public, Options{}).(*publicTransport); !ok {
		t.Fatal("a Public transport must check each request's URL")
	}
	base := func(rt http.RoundTripper) *http.Transport {
		switch tr := rt.(type) {
		case *http.Transport:
			return tr
		case *publicTransport:
			return tr.base
		case overridable:
			if inner, ok := tr.base.(*http.Transport); ok {
				return inner
			}
		}
		t.Fatalf("unexpected transport %T", rt)
		return nil
	}
	for name, rt := range map[string]http.RoundTripper{
		"n.Client(Trusted)": n.Client(Trusted, Options{}).Transport, "n.Client(Public)": n.Client(Public, Options{}).Transport,
		"TrustedClient": TrustedClient(Options{}).Transport, "PublicClient": PublicClient(Options{}).Transport,
		"n.Transport(Trusted)": n.Transport(Trusted, Options{}), "PublicTransport": PublicTransport(Options{}),
	} {
		if tr := base(rt); tr.Proxy != nil || tr.DialContext == nil {
			t.Errorf("%s: Proxy set or DialContext missing", name)
		}
	}
	if _, ok := n.Client(Trusted, Options{}).Transport.(*http.Transport); !ok {
		t.Fatal("n.Client(Trusted) does not use a plain *http.Transport")
	}
}
