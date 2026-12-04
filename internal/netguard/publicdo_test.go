package netguard

import (
	"context"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestPublicDoReturnsClassOnlyErrors: a Public client's own Do returns a
// *url.Error that holds the capability URL; PublicDo returns an error whose
// text holds neither the host, the path nor the query, and still classes.
func TestPublicDoReturnsClassOnlyErrors(t *testing.T) {
	resolver := newStubResolver()
	resolver.set(secretHost, addrs("93.184.216.34"))
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := closed.Addr().String()
	_ = closed.Close()
	direct := &directRecorder{routes: map[string]string{"93.184.216.34:443": closedAddr}}
	n := testNetwork(t, "", "off", resolver, direct)
	client := n.Client(Public, Options{DialTimeout: 400 * time.Millisecond, Timeout: 2 * time.Second})
	const target = "https://" + secretHost + "/push/capability?token=hunter2"

	req := mustRequest(t, target)
	if _, err := client.Do(req); err == nil || !strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("setup: the plain Do error should name the URL, got %v", err)
	}
	resp, err := PublicDo(client, mustRequest(t, target))
	if err == nil || resp != nil {
		t.Fatalf("PublicDo = %v, %v, want an error and no response", resp, err)
	}
	for _, banned := range []string{"hunter2", "capability", secretHost, "https://"} {
		if strings.Contains(err.Error(), banned) {
			t.Errorf("the PublicDo error names %q: %v", banned, err)
		}
	}
	if ErrorClass(err) != ClassConnect {
		t.Errorf("class %q, want %q", ErrorClass(err), ClassConnect)
	}
	// A refused scheme keeps its class too.
	_, err = PublicDo(client, mustRequest(t, "http://"+secretHost+"/push?token=hunter2"))
	if ErrorClass(err) != ClassRefused || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("a refused scheme: class %q, %v", ErrorClass(err), err)
	}
}

// TestScrubConnHidesRemoteAddr: a Public connection's RemoteAddr is a
// placeholder, so nothing that logs it names the destination.
func TestScrubConnHidesRemoteAddr(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	resolver := newStubResolver()
	resolver.set(secretHost, addrs("93.184.216.34"))
	direct := &directRecorder{routes: map[string]string{"93.184.216.34:443": ln.Addr().String()}}
	n := testNetwork(t, "", "off", resolver, direct)
	conn, err := n.Dialer(Public, Options{DialTimeout: time.Second}).DialContext(context.Background(), "tcp", secretHost+":443")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if got := conn.RemoteAddr().String(); strings.Contains(got, "127.0.0.1") || strings.Contains(got, "93.184") {
		t.Errorf("RemoteAddr() = %q names the destination", got)
	}
}

// TestCanceledTLSHandshakeIsClassedCanceled: cancelling the context while a
// Public TLS handshake runs is a cancel, not a TLS failure.
func TestCanceledTLSHandshakeIsClassedCanceled(t *testing.T) {
	silent := silentListener(t)
	resolver := newStubResolver()
	resolver.set(secretHost, addrs("93.184.216.34"))
	direct := &directRecorder{routes: map[string]string{"93.184.216.34:443": silent.Addr().String()}}
	n := testNetwork(t, "", "off", resolver, direct)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	_, err := n.Dialer(Public, Options{DialTimeout: 2 * time.Second, TLSHandshakeTimeout: 5 * time.Second}).DialTLSContext(ctx, "tcp", secretHost+":443", nil)
	if ErrorClass(err) != ClassCanceled {
		t.Fatalf("class %q, want %q (%v)", ErrorClass(err), ClassCanceled, err)
	}
}

func mustRequest(t *testing.T, url string) *http.Request { return newRequest(t, http.MethodGet, url) }
