package netguard

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/websocket"
)

// TestPublicDialResolvesOnceAndDialsTheCheckedAddress is the DNS-rebinding
// test: the resolver answers a public address on the first lookup and a
// private one on every lookup after. A Public dial looks the name up once,
// checks that answer, and connects to exactly that address; the private
// answer is never used. The next dial resolves again, gets the private
// answer, and is refused without dialing.
func TestPublicDialResolvesOnceAndDialsTheCheckedAddress(t *testing.T) {
	backend, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	go func() {
		for {
			c, err := backend.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	resolver := newStubResolver()
	resolver.set("rebind.example.com", addrs("93.184.216.34"), addrs("10.0.0.7"))
	direct := &directRecorder{routes: map[string]string{"93.184.216.34:443": backend.Addr().String()}}
	n := testNetwork(t, "", "off", resolver, direct)
	d := n.Dialer(Public, Options{})

	conn, err := d.DialContext(context.Background(), "tcp", "rebind.example.com:443")
	if err != nil {
		t.Fatalf("first dial: %v", err)
	}
	_ = conn.Close()
	if got := resolver.count("rebind.example.com"); got != 1 {
		t.Fatalf("the name was resolved %d times for one dial, want 1", got)
	}
	if got := direct.seen(); len(got) != 1 || got[0] != "93.184.216.34:443" {
		t.Fatalf("dialed %v, want exactly the checked address 93.184.216.34:443", got)
	}

	_, err = d.DialContext(context.Background(), "tcp", "rebind.example.com:443")
	if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "private") {
		t.Fatalf("second dial after the rebind: want ErrRefused (private), got %v", err)
	}
	if got := direct.seen(); len(got) != 1 {
		t.Fatalf("the rebound address was dialed: %v", got)
	}
}

// TestPublicDialRefusesAnyRefusedAnswer: a name that resolves to a public
// and a private address, or to an IPv4-mapped private address, is refused
// whole, and nothing is dialed.
func TestPublicDialRefusesAnyRefusedAnswer(t *testing.T) {
	resolver := newStubResolver()
	resolver.set("mixed.example.com", addrs("93.184.216.34", "192.168.0.10"))
	resolver.set("mapped.example.com", addrs("::ffff:127.0.0.1"))
	resolver.set("ula.example.com", addrs("fd00::1"))
	direct := &directRecorder{}
	d := testNetwork(t, "", "off", resolver, direct).Dialer(Public, Options{})
	for _, host := range []string{"mixed.example.com", "mapped.example.com", "ula.example.com"} {
		if _, err := d.DialContext(context.Background(), "tcp", host+":443"); !errors.Is(err, ErrRefused) {
			t.Errorf("%s: want ErrRefused, got %v", host, err)
		}
	}
	if _, err := d.DialContext(context.Background(), "tcp", "missing.example.com:443"); err == nil || strings.Contains(err.Error(), "missing.example.com") {
		t.Errorf("an unresolvable name: want an error that does not name it, got %v", err)
	}
	if got := direct.seen(); len(got) != 0 {
		t.Fatalf("refused names were dialed: %v", got)
	}
}

// TestTrustedDialAllowsPrivateAddresses: a Trusted dial reaches LAN and
// loopback peers, and resolves names with the system, not the Public check.
func TestTrustedDialAllowsPrivateAddresses(t *testing.T) {
	resolver := newStubResolver()
	direct := &directRecorder{}
	d := testNetwork(t, "", "off", resolver, direct).Dialer(Trusted, Options{})
	for _, address := range []string{"192.168.1.20:8333", "10.0.0.5:9333", "127.0.0.1:9333", "peer.lan:8333"} {
		_, _ = d.DialContext(context.Background(), "tcp", address)
	}
	got := direct.seen()
	if len(got) != 4 || got[0] != "192.168.1.20:8333" || got[3] != "peer.lan:8333" {
		t.Fatalf("Trusted dials = %v, want each address dialed as given", got)
	}
	if resolver.total() != 0 {
		t.Fatal("a Trusted direct dial must not use the Public resolver")
	}
}

// TestOnionWithoutProxyIsRefused: with mode off (proxy set or not) and
// with mode onion but no proxy, a .onion host is refused for both kinds,
// before any connection or lookup.
func TestOnionWithoutProxyIsRefused(t *testing.T) {
	socks := newFakeSOCKS5(t, nil)
	for _, s := range []struct{ proxy, mode string }{{"", "off"}, {socks.url(), "off"}, {"", "onion"}} {
		resolver := newStubResolver()
		direct := &directRecorder{}
		n := testNetwork(t, s.proxy, s.mode, resolver, direct)
		for _, kind := range []Kind{Trusted, Public} {
			for _, host := range []string{"abcdefghijklmnopqrstuvwxyz234567.onion:80", "ABC.ONION.:443"} {
				_, err := n.Dialer(kind, Options{}).DialContext(context.Background(), "tcp", host)
				if !errors.Is(err, ErrOnionNeedsProxy) {
					t.Errorf("proxy=%q mode=%s %s %s: want ErrOnionNeedsProxy, got %v", s.proxy, s.mode, kind, host, err)
				}
			}
		}
		if len(direct.seen()) != 0 || resolver.total() != 0 {
			t.Errorf("proxy=%q mode=%s: a .onion host was looked up or dialed", s.proxy, s.mode)
		}
	}
	if got := socks.seen(); len(got) != 0 {
		t.Fatalf("mode off used the proxy: %v", got)
	}
}

// TestOnionModeSplitsByHost: under mode onion, a .onion host goes to the
// proxy as a name and every other host goes direct.
func TestOnionModeSplitsByHost(t *testing.T) {
	socks := newFakeSOCKS5(t, nil)
	resolver := newStubResolver()
	resolver.set("clear.example.com", addrs("93.184.216.34"))
	direct := &directRecorder{}
	n := testNetwork(t, socks.url(), "onion", resolver, direct)
	_, _ = n.Dialer(Trusted, Options{}).DialContext(context.Background(), "tcp", "seed.example.com:8333")
	_, _ = n.Dialer(Public, Options{}).DialContext(context.Background(), "tcp", "clear.example.com:443")
	_, _ = n.Dialer(Public, Options{}).DialContext(context.Background(), "tcp", "abcdefghijklmnop.onion:443")
	if got := direct.seen(); len(got) != 2 || got[0] != "seed.example.com:8333" || got[1] != "93.184.216.34:443" {
		t.Fatalf("direct dials = %v, want the two clearnet hosts", got)
	}
	seen := socks.seen()
	if len(seen) != 1 || seen[0].atyp != 3 || seen[0].host != "abcdefghijklmnop.onion" || seen[0].port != 443 {
		t.Fatalf("the proxy saw %+v, want only the .onion name", seen)
	}
}

func TestDialRefusesNonTCPAndBadAddresses(t *testing.T) {
	d := testNetwork(t, "", "off", newStubResolver(), &directRecorder{}).Dialer(Trusted, Options{})
	for _, c := range []struct{ network, address string }{{"udp", "example.com:53"}, {"unix", "/tmp/x"}, {"tcp", "example.com"}, {"tcp", "example.com:0"}, {"tcp", "example.com:70000"}} {
		if _, err := d.DialContext(context.Background(), c.network, c.address); err == nil {
			t.Errorf("dial %s %s succeeded", c.network, c.address)
		}
	}
}

func TestNewValidatesSettings(t *testing.T) {
	for _, s := range []struct{ proxy, mode string }{
		{"", "all"}, {"socks5://127.0.0.1:9050", "onion"}, {"http://127.0.0.1:9050", "all"},
		{"socks5h://127.0.0.1", "all"}, {"socks5h://u:p@127.0.0.1:9050", "all"}, {"", "everything"},
	} {
		if _, err := New(s.proxy, s.mode); err == nil {
			t.Errorf("New(%q, %q) accepted", s.proxy, s.mode)
		}
	}
	n, err := New("socks5h://127.0.0.1:9050", "all")
	if err != nil || n.Settings().Proxy != "127.0.0.1:9050" || n.Settings().Mode != "all" {
		t.Fatalf("New = %+v, %v", n, err)
	}
}

// TestConfigureReachesDialersBuiltEarlier: package-level Dialers and
// clients read the process-wide Network at each dial, so one built before
// Configure follows the configured mode. Restores the default afterwards.
func TestConfigureReachesDialersBuiltEarlier(t *testing.T) {
	t.Cleanup(func() { current.Store(nil) })
	if Default().Settings().Mode != "off" {
		t.Fatalf("the default Network is %+v, want mode off", Default().Settings())
	}
	early := TrustedDialer(Options{DialTimeout: 2 * time.Second})
	earlyClient := TrustedClient(Options{Timeout: 2 * time.Second})
	socks := newFakeSOCKS5(t, nil)
	if err := Configure(socks.url(), "all"); err != nil {
		t.Fatal(err)
	}
	if err := Configure("", "all"); err == nil {
		t.Fatal("Configure accepted mode all with no proxy")
	}
	if Default().Settings().Proxy == "" {
		t.Fatal("a refused Configure replaced the working Network")
	}
	_, _ = early.DialContext(context.Background(), "tcp", "early.example.com:8333")
	_, _ = earlyClient.Get("http://client.example.com/")
	seen := socks.seen()
	if len(seen) != 2 || seen[0].host != "early.example.com" || seen[1].host != "client.example.com" {
		t.Fatalf("the proxy saw %+v, want both dials made after Configure", seen)
	}
}

// TestPublicDialSplitsTheDeadlineAcrossAddresses: a name with two public
// addresses whose first never answers still connects to the second, well
// inside DialTimeout, because each address gets only its share.
func TestPublicDialSplitsTheDeadlineAcrossAddresses(t *testing.T) {
	backend, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	go func() {
		for {
			c, err := backend.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	resolver := newStubResolver()
	resolver.set("two.example.com", addrs("93.184.216.34", "93.184.216.35"))
	direct := &directRecorder{
		hang:   map[string]bool{"93.184.216.34:443": true},
		routes: map[string]string{"93.184.216.35:443": backend.Addr().String()},
	}
	d := testNetwork(t, "", "off", resolver, direct).Dialer(Public, Options{DialTimeout: 4 * time.Second})
	start := time.Now()
	conn, err := d.DialContext(context.Background(), "tcp", "two.example.com:443")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("the second address was not reached: %v (after %s)", err, elapsed)
	}
	_ = conn.Close()
	if elapsed > 3*time.Second {
		t.Fatalf("the dial took %s; the black-holed address used more than its half of the 4s", elapsed)
	}
	if got := direct.seen(); len(got) != 2 || got[0] != "93.184.216.34:443" || got[1] != "93.184.216.35:443" {
		t.Fatalf("dialed %v, want both checked addresses in order", got)
	}
}

// TestZeroKindAndZeroDialerFailClosed: the zero Kind is Public, any value
// other than Trusted is treated as Public, and a zero Dialer applies the
// Public rules on the process-wide Network: it refuses loopback and
// plaintext WebSocket without connecting.
func TestZeroKindAndZeroDialerFailClosed(t *testing.T) {
	var zero Kind
	if zero != Public || zero.String() != "public" || Kind(7).String() != "public" || Trusted.String() != "trusted" {
		t.Fatalf("Kind(0) = %v (%d), Kind(7) = %v", zero, zero, Kind(7))
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var accepted atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			_ = c.Close()
		}
	}()
	odd := testNetwork(t, "", "off", newStubResolver(), &directRecorder{}).Dialer(Kind(7), Options{})
	for name, d := range map[string]*Dialer{"zero Dialer": {}, "Kind(7) Dialer": odd} {
		if d.Kind() != Public {
			t.Errorf("%s: Kind() = %v, want public", name, d.Kind())
		}
		if _, err := d.DialContext(context.Background(), "tcp", ln.Addr().String()); !errors.Is(err, ErrRefused) {
			t.Errorf("%s reached loopback: %v", name, err)
		}
		if _, err := d.DialTLSContext(context.Background(), "tcp", ln.Addr().String(), nil); !errors.Is(err, ErrRefused) {
			t.Errorf("%s TLS reached loopback: %v", name, err)
		}
		cfg, _ := websocket.NewConfig("ws://example.com/", "http://localhost")
		if _, err := d.DialWebsocket(context.Background(), cfg); !errors.Is(err, ErrRefused) {
			t.Errorf("%s opened a plaintext WebSocket: %v", name, err)
		}
	}
	if accepted.Load() != 0 {
		t.Fatal("a fail-closed Dialer connected")
	}
}
