package gateway

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/acme"
)

type ipRecordingCache struct {
	*Cache
	puts atomic.Int64
}

func (c *ipRecordingCache) Put(ctx context.Context, key string, data []byte) error {
	c.puts.Add(1)
	return c.Cache.Put(ctx, key, data)
}

func TestIPCertHTTPChallengeScopeAndIsolation(t *testing.T) {
	clock := newFakeIPClock()
	accepted := make(chan *acme.Challenge, 1)
	release := make(chan struct{})
	fake := &fakeIPACME{clock: clock, onAccept: func(ctx context.Context, challenge *acme.Challenge) error {
		accepted <- challenge
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
	dataDir := t.TempDir()
	m := fakeIPManager(t, IPCertConfig{DataDir: dataDir, IPs: []string{ipCertTestV4.String()}, AcceptTOS: true}, fake)
	var sent atomic.Int64
	cache := &ipRecordingCache{Cache: NewCache(filepath.Join(dataDir, "acme"), func(string, []byte, time.Time) int {
		sent.Add(1)
		return 1
	}, nil, []string{"allowed-peer"}, nil)}
	counters := &Counters{}
	named := NewACMEManager(ACMEManagerConfig{Cache: cache, APIHost: "vanity.example", Counters: counters})
	ips := NewAPIIPSet([]string{ipCertTestV4.String(), ipCertTestV6.String()})
	handler := NewHTTPServerWithAPIIPs("", named, nil, "vanity.example", ips, m).Handler
	baseline := NewHTTPServerWithAPIIPs("", named, nil, "vanity.example", ips).Handler
	startFakeIPManager(t, m)
	challenge := awaitIPTest(t, accepted)
	path := ipChallengePrefix + challenge.Token
	request := func(handler http.Handler, method, host, path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://"+host+path, nil)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	for _, tc := range []struct {
		method, host, path string
		status             int
		body               string
	}{
		{http.MethodGet, ipCertTestV4.String() + ":80", path, 200, challenge.Token + ".response"},
		{http.MethodHead, ipCertTestV4.String(), path, 200, ""},
	} {
		w := request(handler, tc.method, tc.host, tc.path)
		if w.Code != tc.status || w.Body.String() != tc.body || w.Header().Get("Content-Type") != "text/plain" && tc.status == 200 {
			t.Errorf("%s %s%s = %d, %q, %v", tc.method, tc.host, tc.path, w.Code, w.Body, w.Header())
		}
	}
	if counters.ACMERefusedHost.Load() != 0 {
		t.Fatal("pending GET or HEAD was passed to autocert")
	}
	checkFallback := func(method, host, path string) {
		before := counters.ACMERefusedHost.Load()
		want := request(baseline, method, host, path)
		baselineCount := counters.ACMERefusedHost.Load()
		got := request(handler, method, host, path)
		if got.Code != want.Code || got.Body.String() != want.Body.String() || !reflect.DeepEqual(got.Header(), want.Header()) ||
			counters.ACMERefusedHost.Load()-baselineCount != baselineCount-before {
			t.Errorf("%s %s%s did not fall through unchanged", method, host, path)
		}
	}
	checkFallback(http.MethodPost, ipCertTestV4.String(), path)
	checkFallback(http.MethodGet, ipCertTestV4.String(), ipChallengePrefix+"wrong")
	checkFallback(http.MethodGet, "["+ipCertTestV6.String()+"]", path)
	checkFallback(http.MethodGet, "198.51.100.11", path)
	checkFallback(http.MethodGet, "vanity.example", path)
	checkFallback(http.MethodGet, "unknown.example", path)
	checkFallback(http.MethodGet, ipCertTestV4.String(), "/status?q=1")
	close(release)
	awaitIPTest(t, clock.waits)
	checkFallback(http.MethodGet, ipCertTestV4.String(), path)
	if cache.puts.Load() != 0 || sent.Load() != 0 {
		t.Fatalf("IP challenge escaped into the shared cache (%d puts) or mesh (%d sends)", cache.puts.Load(), sent.Load())
	}
}

type ipTestConn struct {
	net.Conn
	local *net.TCPAddr
}

func (c ipTestConn) LocalAddr() net.Addr { return c.local }

func TestIPCertTLSSelection(t *testing.T) {
	clock := newFakeIPClock()
	fake := &fakeIPACME{clock: clock}
	m := fakeIPManager(t, IPCertConfig{DataDir: t.TempDir(), IPs: []string{ipCertTestV6.String(), ipCertTestV4.String()}, AcceptTOS: true}, fake)
	cancel := startFakeIPManager(t, m)
	awaitIPTest(t, clock.waits)
	awaitIPTest(t, clock.waits)
	counters := &Counters{}
	named := NewACMEManager(ACMEManagerConfig{Counters: counters})
	server := NewHTTPSServerWithIPCerts("", nil, named, counters, m)
	get := server.TLSConfig.GetCertificate
	for _, tc := range []struct{ local, sni, want string }{
		{"::ffff:198.51.100.10", "", ipCertTestV4.String()},
		{ipCertTestV6.String(), "", ipCertTestV6.String()},
		{"10.0.0.1", "", ipCertTestV6.String()},
		{"10.0.0.1", ipCertTestV4.String(), ipCertTestV6.String()},
	} {
		hello := &tls.ClientHelloInfo{ServerName: tc.sni, Conn: ipTestConn{local: &net.TCPAddr{IP: net.ParseIP(tc.local)}}}
		cert, err := get(hello)
		if err != nil || len(cert.Leaf.IPAddresses) != 1 || cert.Leaf.IPAddresses[0].String() != tc.want {
			t.Errorf("local = %s, SNI = %q, want %s, error = %v", tc.local, tc.sni, tc.want, err)
		}
	}
	if _, err := get(&tls.ClientHelloInfo{ServerName: "invalid.example"}); err == nil || err.Error() == "gateway: no valid IP certificate" {
		t.Fatalf("name path did not reach autocert: %v", err)
	}
	cancel()
	clock.advance(clock.Now().Add(161 * time.Hour))
	if _, err := get(&tls.ClientHelloInfo{}); err == nil {
		t.Fatal("empty-SNI handshake had no valid cert but succeeded")
	}
	if counters.TLSHandshakes.Load() != 6 || counters.CertErrors.Load() != 1 {
		t.Fatalf("handshakes = %d, cert errors = %d", counters.TLSHandshakes.Load(), counters.CertErrors.Load())
	}
}
