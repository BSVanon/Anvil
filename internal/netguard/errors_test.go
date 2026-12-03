package netguard

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

// secretHost is the user-supplied destination no Public error may name.
const secretHost = "secret-user-dest.example.com"

// assertNamesNothing fails if err's text holds any of the given strings.
// For an http.Client error it checks the error inside the *url.Error,
// whose own text names the request URL by design (callers log the class).
func assertNamesNothing(t *testing.T, what string, err error, banned ...string) {
	t.Helper()
	if err == nil {
		t.Errorf("%s: no error", what)
		return
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	for _, s := range banned {
		if s != "" && strings.Contains(err.Error(), s) {
			t.Errorf("%s: the error names %q: %v", what, s, err)
		}
	}
}

// TestProxyErrorsNameNoDestinationOrProxy: through a dead proxy, a stalled
// proxy and a live proxy that cannot reach the target, every error of
// either kind carries its class and names neither the destination nor the
// proxy.
func TestProxyErrorsNameNoDestinationOrProxy(t *testing.T) {
	stalled := silentListener(t)
	dead := deadProxyURL(t)
	live := newFakeSOCKS5(t, nil)
	for _, tc := range []struct {
		name, proxy, class string
	}{
		{"dead proxy", dead, ClassProxyUnreachable},
		{"stalled proxy", "socks5h://" + stalled.Addr().String(), ClassTimeout},
		{"live proxy without a route", live.url(), ClassConnect},
	} {
		proxyHost, proxyPort, _ := net.SplitHostPort(strings.TrimPrefix(tc.proxy, "socks5h://"))
		n := testNetwork(t, tc.proxy, "all", newStubResolver(), &directRecorder{})
		opts := Options{DialTimeout: 400 * time.Millisecond, TLSHandshakeTimeout: 400 * time.Millisecond, Timeout: 2 * time.Second}
		for _, kind := range []Kind{Trusted, Public} {
			what := tc.name + " " + kind.String()
			_, err := n.Dialer(kind, opts).DialContext(context.Background(), "tcp", secretHost+":443")
			if ErrorClass(err) != tc.class {
				t.Errorf("%s: class %q, want %q (%v)", what, ErrorClass(err), tc.class, err)
			}
			assertNamesNothing(t, what+" dial", err, secretHost, proxyHost, proxyPort)
			_, err = n.Client(kind, opts).Get("https://" + secretHost + "/push/abc?token=xyz")
			if ErrorClass(err) != tc.class {
				t.Errorf("%s client: class %q, want %q (%v)", what, ErrorClass(err), tc.class, err)
			}
			assertNamesNothing(t, what+" client", err, secretHost, proxyHost, proxyPort, "token")
		}
	}
	if err := ProbeProxy(context.Background(), dead, time.Second); err == nil {
		t.Error("the probe of a dead proxy succeeded")
	} else {
		host, port, _ := net.SplitHostPort(strings.TrimPrefix(dead, "socks5h://"))
		assertNamesNothing(t, "ProbeProxy", err, host, port)
	}
}

// TestPublicDirectErrorsNameNoDestination: direct Public failures -- a
// name that does not resolve, an address that refuses, one that never
// answers, a server that is not TLS, a certificate for another name, and
// an I/O error on an open connection -- name neither the destination nor
// the address it resolved to.
func TestPublicDirectErrorsNameNoDestination(t *testing.T) {
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := closed.Addr().String()
	_ = closed.Close()
	garbage, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer garbage.Close()
	go func() {
		for {
			c, err := garbage.Accept()
			if err != nil {
				return
			}
			_, _ = io.WriteString(c, "garbage-not-tls\r\n")
			_ = c.Close()
		}
	}()
	f := newPublicTLSFixture(t) // its certificate covers example.com names, not example.net
	silent := silentListener(t)
	resolver := newStubResolver()
	resolver.set(secretHost, addrs("93.184.216.34"))
	resolver.set("secret.example.net", addrs("93.184.216.36"))
	direct := &directRecorder{
		routes: map[string]string{"93.184.216.34:443": closedAddr, "93.184.216.34:8443": garbage.Addr().String(),
			"93.184.216.34:9443": silent.Addr().String(), "93.184.216.36:" + f.port: f.server.Listener.Addr().String()},
		hang: map[string]bool{"93.184.216.34:444": true},
	}
	n := testNetwork(t, "", "off", resolver, direct)
	d := n.Dialer(Public, Options{DialTimeout: 400 * time.Millisecond, TLSConfig: f.tlsConfig()})
	banned := []string{secretHost, "secret.example.net", "93.184.216.3", "127.0.0.1"}
	ctx := context.Background()

	_, err = d.DialContext(ctx, "tcp", "missing.example.com:443")
	if ErrorClass(err) != ClassDNS {
		t.Errorf("an unresolvable name: class %q (%v)", ErrorClass(err), err)
	}
	assertNamesNothing(t, "dns", err, "missing.example.com")
	for _, tc := range []struct{ port, class string }{{"443", ClassConnect}, {"444", ClassTimeout}} {
		_, err = d.DialContext(ctx, "tcp", net.JoinHostPort(secretHost, tc.port))
		if ErrorClass(err) != tc.class {
			t.Errorf("port %s: class %q, want %q (%v)", tc.port, ErrorClass(err), tc.class, err)
		}
		assertNamesNothing(t, "dial port "+tc.port, err, banned...)
	}
	_, err = d.DialTLSContext(ctx, "tcp", secretHost+":8443", nil)
	if ErrorClass(err) != ClassTLS {
		t.Errorf("a non-TLS server: class %q (%v)", ErrorClass(err), err)
	}
	assertNamesNothing(t, "not TLS", err, banned...)
	_, err = d.DialTLSContext(ctx, "tcp", net.JoinHostPort("secret.example.net", f.port), nil)
	if ErrorClass(err) != ClassTLS {
		t.Errorf("a certificate for another name: class %q (%v)", ErrorClass(err), err)
	}
	assertNamesNothing(t, "wrong certificate", err, banned...)
	_, err = n.Client(Public, Options{TLSConfig: f.tlsConfig(), Timeout: 2 * time.Second}).Get("https://" + net.JoinHostPort("secret.example.net", f.port) + "/ok")
	if ErrorClass(err) != ClassTLS {
		t.Errorf("a client to a certificate for another name: class %q (%v)", ErrorClass(err), err)
	}
	assertNamesNothing(t, "client wrong certificate", err, banned...)

	conn, err := d.DialContext(ctx, "tcp", secretHost+":9443")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(-time.Second))
	_, err = conn.Read(make([]byte, 1))
	var ne net.Error
	if !errors.Is(err, os.ErrDeadlineExceeded) || !errors.As(err, &ne) || !ne.Timeout() {
		t.Errorf("a scrubbed read error lost its timeout: %v", err)
	}
	assertNamesNothing(t, "read on an open connection", err, banned...)
}

// TestErrorClassVocabulary: ErrorClass maps each kind of failure to one
// fixed class, through wrapping.
func TestErrorClassVocabulary(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{nil, ""},
		{refused("loopback"), ClassRefused},
		{ErrOnionNeedsProxy, ClassOnionNeedsProxy},
		{ErrProxyRequired, ClassProxyUnreachable},
		{ErrProxyNotAnswering, ClassProxyUnreachable},
		{context.DeadlineExceeded, ClassTimeout},
		{&net.DNSError{Err: "no such host", Name: "x.example", IsNotFound: true}, ClassDNS},
		{tls.RecordHeaderError{Msg: "tls: first record does not look like a TLS handshake"}, ClassTLS},
		{&net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}, ClassConnect},
		{errors.New("something else"), ClassOther},
		{classify(ClassTLS, "", nil), ClassTLS},
		{classify(ClassConnect, "", context.DeadlineExceeded), ClassTimeout},
		{&url.Error{Op: "Get", URL: "https://" + secretHost, Err: classify(ClassDNS, "", nil)}, ClassDNS},
		{&url.Error{Op: "Get", URL: "https://" + secretHost, Err: refused("private")}, ClassRefused},
	} {
		if got := ErrorClass(tc.err); got != tc.want {
			t.Errorf("ErrorClass(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
	timeout := classify(ClassConnect, "", os.ErrDeadlineExceeded)
	var ne net.Error
	if !errors.As(timeout, &ne) || !ne.Timeout() || !errors.Is(timeout, os.ErrDeadlineExceeded) {
		t.Errorf("a classified timeout must stay a net.Error timeout and keep its sentinel: %v", timeout)
	}
}
