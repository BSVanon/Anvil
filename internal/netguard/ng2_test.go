package netguard

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestLocalDNSIsRefusedInAllMode: in net.proxy_mode all the node never looks
// a name up itself, so every local lookup is refused and the doctor skips its
// own DNS checks; in any other mode the lookups work.
func TestLocalDNSIsRefusedInAllMode(t *testing.T) {
	resetProcessNetwork(t)
	socks := newFakeSOCKS5(t, nil)
	if err := Configure(socks.url(), "all"); err != nil {
		t.Fatal(err)
	}
	if LocalDNSAllowed() {
		t.Fatal("LocalDNSAllowed = true in all mode")
	}
	ctx := context.Background()
	if _, err := LookupIPAddr(ctx, "example.com"); !errors.Is(err, ErrLocalDNSOff) {
		t.Fatalf("LookupIPAddr error = %v, want ErrLocalDNSOff", err)
	}
	if _, err := LookupTXT(ctx, "example.com"); !errors.Is(err, ErrLocalDNSOff) {
		t.Fatalf("LookupTXT error = %v, want ErrLocalDNSOff", err)
	}
	if _, err := LookupCNAME(ctx, "example.com"); !errors.Is(err, ErrLocalDNSOff) {
		t.Fatalf("LookupCNAME error = %v, want ErrLocalDNSOff", err)
	}
	if _, err := (SystemResolver{}).LookupIPAddr(ctx, "example.com"); !errors.Is(err, ErrLocalDNSOff) {
		t.Fatalf("SystemResolver error = %v, want ErrLocalDNSOff", err)
	}
	if len(socks.seen()) != 0 {
		t.Fatalf("a refused lookup reached the proxy: %v", socks.seen())
	}
}

func TestLocalDNSWorksOutsideAllMode(t *testing.T) {
	resetProcessNetwork(t)
	if err := Configure("", "off"); err != nil {
		t.Fatal(err)
	}
	if !LocalDNSAllowed() {
		t.Fatal("LocalDNSAllowed = false with the proxy off")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	addrs, err := LookupIPAddr(ctx, "localhost")
	if err != nil || len(addrs) == 0 {
		t.Fatalf("LookupIPAddr(localhost) = %v, %v", addrs, err)
	}
}

func TestReadingLocalDNSPolicyDoesNotMarkTheNetworkDialed(t *testing.T) {
	resetProcessNetwork(t)
	if err := Configure("", "off"); err != nil {
		t.Fatal(err)
	}
	if !LocalDNSAllowed() {
		t.Fatal("LocalDNSAllowed = false with the proxy off")
	}
	if err := Configure("socks5h://127.0.0.1:1", "all"); err != nil {
		t.Fatalf("Configure after LocalDNSAllowed: %v", err)
	}
}

// TestLoopbackHelpersStayOffTheProxy: the loopback client reaches this
// host's own port directly even in all mode, and refuses any other
// destination before it dials.
func TestLoopbackHelpersStayOffTheProxy(t *testing.T) {
	resetProcessNetwork(t)
	socks := newFakeSOCKS5(t, nil)
	if err := Configure(socks.url(), "all"); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }))
	t.Cleanup(srv.Close)

	resp, err := LoopbackClient(Options{}).Get(srv.URL)
	if err != nil {
		t.Fatalf("loopback request: %v", err)
	}
	_ = resp.Body.Close()
	resp, err = ClientForURL(srv.URL, Options{}).Get(srv.URL)
	if err != nil {
		t.Fatalf("ClientForURL loopback request: %v", err)
	}
	_ = resp.Body.Close()
	if len(socks.seen()) != 0 {
		t.Fatalf("loopback traffic went through the proxy: %v", socks.seen())
	}

	if _, err := LoopbackDialer(time.Second)(context.Background(), "tcp", "8.8.8.8:80"); !errors.Is(err, ErrNotLoopback) {
		t.Fatalf("loopback dial of a public address: %v, want ErrNotLoopback", err)
	}
	if _, err := LoopbackClient(Options{}).Get("http://node.example:80/"); !errors.Is(err, ErrNotLoopback) {
		t.Fatalf("loopback client to a name: %v, want ErrNotLoopback", err)
	}
	if len(socks.seen()) != 0 {
		t.Fatalf("a refused loopback request reached the proxy: %v", socks.seen())
	}
}

func TestLocalTransportOnlyDialsLocalClassesAndNeverUsesTheProxy(t *testing.T) {
	resetProcessNetwork(t)
	socks := newFakeSOCKS5(t, nil)
	if err := Configure(socks.url(), "all"); err != nil {
		t.Fatal(err)
	}
	for _, address := range []string{"192.168.1.20:1", "[fe80::1%lo]:1"} {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		_, err := LocalDialer(20*time.Millisecond)(ctx, "tcp", address)
		cancel()
		if errors.Is(err, ErrNotLocal) {
			t.Errorf("local address %s was refused as non-local", address)
		}
	}
	if _, err := LocalDialer(time.Second)(context.Background(), "tcp", "8.8.8.8:80"); !errors.Is(err, ErrNotLocal) {
		t.Fatalf("public address error = %v, want ErrNotLocal", err)
	}
	if len(socks.seen()) != 0 {
		t.Fatalf("LocalDialer used the proxy: %v", socks.seen())
	}
}

func TestIsLoopbackHost(t *testing.T) {
	for host, want := range map[string]bool{
		"localhost": true, "LOCALHOST.": true, "127.0.0.1": true, "127.9.9.9": true, "::1": true, "[::1]": true,
		"::ffff:127.0.0.1": true, "8.8.8.8": false, "node.example": false, "0.0.0.0": false, "": false, "fe80::1%eth0": false,
	} {
		if got := IsLoopbackHost(host); got != want {
			t.Errorf("IsLoopbackHost(%q) = %v, want %v", host, got, want)
		}
	}
}

// TestExchangeDialerResolvesNamesOnceAndDialsOnlyCheckedAddresses replaces
// the regression-pinning name refusal: a public answer is dialed exactly as
// checked, while loopback, private and refused literals never reach a socket.
func TestExchangeDialerResolvesNamesOnceAndDialsOnlyCheckedAddresses(t *testing.T) {
	resolver := newStubResolver()
	resolver.set("peer.example", addrs("93.184.216.34"))
	resolver.set("loopback.example", addrs("127.0.0.1"))
	resolver.set("private.example", addrs("10.0.0.1"))
	n := testNetwork(t, "", "off", resolver, &directRecorder{})
	var dialed []string
	n.direct = func(Kind, time.Duration) dialFunc {
		return func(_ context.Context, _ string, stringAddress string) (net.Conn, error) {
			dialed = append(dialed, stringAddress)
			client, server := net.Pipe()
			_ = server.Close()
			return client, nil
		}
	}
	d := &Dialer{kind: Public, opts: Options{DialTimeout: time.Second}, network: n, exchange: true}
	conn, err := d.DialContext(context.Background(), "tcp", "peer.example:8333")
	if err != nil {
		t.Fatalf("public name: %v", err)
	}
	_ = conn.Close()
	if resolver.count("peer.example") != 1 || len(dialed) != 1 || dialed[0] != "93.184.216.34:8333" {
		t.Fatalf("lookups=%d dials=%v, want one lookup and the checked address", resolver.count("peer.example"), dialed)
	}
	for _, address := range []string{"loopback.example:8333", "private.example:8333", "127.0.0.1:8333", "10.0.0.1:8333", "[::1]:8333", "[2001:2::1]:8333", "[3fff::1]:8333", "[5f00::1]:8333", "[100:0:0:1::1]:8333", "no-port"} {
		if _, err := d.DialContext(context.Background(), "tcp", address); !errors.Is(err, ErrRefused) {
			t.Errorf("exchange dial %s: %v, want ErrRefused", address, err)
		}
	}
	if len(dialed) != 1 {
		t.Fatalf("a refused exchange address was dialed: %v", dialed)
	}
}

func TestExchangeDialerSendsNamesUnresolvedInProxyModes(t *testing.T) {
	socks := newFakeSOCKS5(t, nil)
	for _, mode := range []string{"onion", "all"} {
		resolver := newStubResolver()
		direct := &directRecorder{}
		n := testNetwork(t, socks.url(), mode, resolver, direct)
		d := &Dialer{kind: Public, opts: Options{DialTimeout: time.Second}, network: n, exchange: true}
		target := mode + ".example:8333"
		_, _ = d.DialContext(context.Background(), "tcp", target)
		seen := socks.seen()
		if len(seen) == 0 || seen[len(seen)-1].target() != target || seen[len(seen)-1].atyp != 3 {
			t.Errorf("mode %s proxy requests = %v, want unresolved %s", mode, seen, target)
		}
		if resolver.total() != 0 || len(direct.seen()) != 0 {
			t.Errorf("mode %s resolved or dialed directly: lookups=%d dials=%v", mode, resolver.total(), direct.seen())
		}
	}
}

func TestTimeoutOptions(t *testing.T) {
	if got := TimeoutOptions(0); got != (Options{}) {
		t.Fatalf("TimeoutOptions(0) = %+v, want zero", got)
	}
	if got := TimeoutOptions(-time.Second); got != (Options{}) {
		t.Fatalf("TimeoutOptions(-1s) = %+v, want zero", got)
	}
	got := TimeoutOptions(45 * time.Second)
	if got.Timeout != 45*time.Second || got.ResponseHeaderTimeout != 45*time.Second {
		t.Fatalf("TimeoutOptions(45s) = %+v", got)
	}
}
