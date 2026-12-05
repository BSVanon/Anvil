package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// chargingServerConfig is a server config that charges 100 sats, with the
// trust_proxy settings trust and hops.
func chargingServerConfig(t *testing.T, trust bool, hops int) ServerConfig {
	return withEarnings(t, ServerConfig{PaymentSatoshis: 100, PayeeScriptHex: testPayeeScript(t),
		TrustProxy: trust, TrustProxyHops: hops})
}

// TestPaymentGateKeysClientsAsTheRateLimiter: the server's gate counts a
// client under the rate limiter's key, with the server's trust_proxy
// settings, so one client is one client to both; a gate built without them
// keys as trust_proxy off.
func TestPaymentGateKeysClientsAsTheRateLimiter(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/data", nil)
	req.RemoteAddr = "192.0.2.10:5000"
	req.Header.Set("X-Forwarded-For", "198.51.100.1, 203.0.113.9")
	for _, tc := range []struct {
		trust bool
		hops  int
		want  string
	}{
		{false, 1, "192.0.2.10"}, // a remote peer's X-Forwarded-For is not trusted
		{true, 1, "203.0.113.9"},
		{true, 2, "198.51.100.1"},
	} {
		pg := newServerPaymentGate(chargingServerConfig(t, tc.trust, tc.hops), nil)
		if got := pg.clientKeyFor(req); got != rateLimitKey(clientIP(req, tc.trust, tc.hops)) || got != tc.want {
			t.Fatalf("trust_proxy=%v hops=%d: key %q, want %q", tc.trust, tc.hops, got, tc.want)
		}
	}
	if got := testGate(t, 100).clientKeyFor(req); got != "192.0.2.10" {
		t.Fatalf("a gate built without the server's settings: key %q, want 192.0.2.10", got)
	}
	one, two := req.Clone(req.Context()), req.Clone(req.Context())
	one.Header.Set("X-Forwarded-For", "2001:db8:1:2::5")
	two.Header.Set("X-Forwarded-For", "2001:db8:1:2::6")
	pg := newServerPaymentGate(chargingServerConfig(t, true, 1), nil)
	if pg.clientKeyFor(one) != pg.clientKeyFor(two) {
		t.Fatal("two addresses in one IPv6 /64 must be one client, as the rate limiter counts them")
	}
}
