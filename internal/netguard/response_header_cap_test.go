package netguard

import (
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// headerCapClient is a Public client on a stub network that reaches a TLS
// server answering with headerCount headers of headerSize bytes each.
func headerCapClient(t *testing.T, opts Options, headerCount, headerSize int) (*http.Client, string) {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		value := strings.Repeat("a", headerSize)
		for i := 0; i < headerCount; i++ {
			w.Header().Add("X-Bsv-Payment-Filler", value)
		}
		w.WriteHeader(http.StatusPaymentRequired)
	}))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	t.Cleanup(srv.Close)
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	resolver := newStubResolver()
	resolver.set("public.example.com", addrs("93.184.216.34"))
	direct := &directRecorder{routes: map[string]string{"93.184.216.34:" + port: srv.Listener.Addr().String()}}
	n := testNetwork(t, "", "off", resolver, direct)
	opts.Timeout = 5 * time.Second
	opts.TLSConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	return n.Client(Public, opts), "https://public.example.com:" + port + "/"
}

// MaxResponseHeaderBytes caps the response headers a Public transport reads:
// a destination sending 1 MiB of headers is refused, and a zero value keeps
// net/http's default, which reads the same headers.
func TestMaxResponseHeaderBytesCapsTheTransport(t *testing.T) {
	client, url := headerCapClient(t, Options{MaxResponseHeaderBytes: 16 << 10}, 64, 16<<10)
	resp, err := client.Get(url)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatalf("1 MiB of response headers was read: %d", resp.StatusCode)
	}

	client, url = headerCapClient(t, Options{MaxResponseHeaderBytes: 16 << 10}, 2, 4<<10)
	resp, err = client.Get(url)
	if err != nil {
		t.Fatalf("8 KiB of response headers under a 16 KiB cap: %v", err)
	}
	_ = resp.Body.Close()

	client, url = headerCapClient(t, Options{}, 64, 16<<10)
	resp, err = client.Get(url)
	if err != nil {
		t.Fatalf("zero must keep net/http's default: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("status = %d", resp.StatusCode)
	}
}
