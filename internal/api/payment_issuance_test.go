package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
)

// issuanceServer is testServer behind a payment gate built from cfg, as
// cmd/anvil/main.go and NewServer build it. Topic probe:priced is published
// with a passthrough price, probe:free without one.
func issuanceServer(t *testing.T, cfg PaymentGateConfig) *Server {
	t.Helper()
	srv := testServer(t)
	cfg.Resolver = NewTopicMonetizationResolver(srv.envelopeStore)
	srv.paymentGate = NewPaymentGate(cfg)
	srv.mux = http.NewServeMux()
	srv.routes()
	for topic, mon := range map[string]*envelope.Monetization{
		"probe:priced": {Model: envelope.MonetizationPassthrough, PayeeLockingScriptHex: appPayeeScript(), PriceSats: 1},
		"probe:free":   nil,
	} {
		env := &envelope.Envelope{Type: "data", Topic: topic, Payload: `{"probe":true}`, Durable: true, Timestamp: time.Now().Unix(), Monetization: mon}
		env.Sign(mustKey(t))
		body, err := env.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/data", bytes.NewReader(body))
		req.Header.Set("X-Anvil-Auth", "test-token")
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("publish %s: %d %s", topic, w.Code, w.Body.String())
		}
	}
	return srv
}

// TestX402ChallengeIssuance records which unauthenticated requests are
// challenged (402) under the default config and live-style configs. It
// predates the removed X402-Proof scheme and originally also tracked nonce
// minting per row; there is nothing left to mint, so being challenged is
// now the whole signal.
func TestX402ChallengeIssuance(t *testing.T) {
	appModels := PaymentGateConfig{AllowPassthrough: true, AllowSplit: true, MaxAppPriceSats: 10000} // config.go defaults
	charging := appModels
	charging.PriceSats, charging.PayeeScriptHex = 5, testPayeeScript(t)
	freeStatusAndData := charging
	freeStatusAndData.EndpointPrices = map[string]int{"/status": 0, "/data": 0}
	pricedData := appModels
	pricedData.PayeeScriptHex, pricedData.EndpointPrices = testPayeeScript(t), map[string]int{"/data": 3}

	type row struct {
		method, target string
		challenged     bool
	}
	for _, tc := range []struct {
		name string
		cfg  PaymentGateConfig
		rows []row
	}{
		// probe:priced's app passthrough price applies only on its own
		// content route, GET /data (isAppContentRoute, content_route.go).
		// /status and /headers/tip are node routes that don't serve
		// probe:priced's content at all; /content/abc is always-free
		// infrastructure (priceForPath); POST /data is a write. Before this
		// rule, a topic's own app price replaced the node's toll — free,
		// here — on every one of these just because ?topic= named it,
		// challenging routes whose response has nothing to do with that
		// topic, and letting a topic's own price (or a token credential)
		// waive what should be the node's unconditional toll on a write.
		{"default config: free node", appModels, []row{
			{"GET", "/data", false},
			{"GET", "/data?topic=probe:free", false},
			{"GET", "/data?topic=probe:priced", true},
			{"GET", "/status?topic=probe:priced", false},
			{"GET", "/headers/tip?topic=probe:priced", false},
			{"GET", "/content/abc?topic=probe:priced", false},
			{"POST", "/data?topic=probe:priced", false},
			{"POST", "/broadcast?topic=probe:priced", false},
			{"GET", "/.well-known/x402?topic=probe:priced", false},
			{"GET", "/getPresentHeight?topic=probe:priced", false},
		}},
		{"charging node, payment_satoshis = 5", charging, []row{
			{"GET", "/status", true},
			{"GET", "/data", true},
			{"GET", "/headers/tip", true},
			{"POST", "/broadcast", true},
			{"GET", "/content/abc", false},
			{"GET", "/.well-known/x402", false},
			{"GET", "/getPresentHeight", false},
		}},
		{"charging node, /status and /data priced 0", freeStatusAndData, []row{
			{"GET", "/status", false},
			{"GET", "/data", false},
			{"GET", "/data?topic=probe:priced", true},
			{"GET", "/headers/tip", true},
		}},
		{"free node, endpoint_prices /data = 3", pricedData, []row{
			{"GET", "/data", true},
			{"GET", "/status", false},
			{"POST", "/broadcast", false},
		}},
		// Behaviour change: at base, a node with no identity.wif or
		// wallet built no gate at all (NewPaymentGate required a
		// nonce provider, which that node has none of), so app-priced
		// reads were served free. NewPaymentGate no longer has any
		// such requirement — appModels alone (AllowPassthrough or
		// AllowSplit, with no node price or payee) is now enough for
		// it to build a gate — so this config is mechanically the
		// same case the "default config: free node" row above
		// exercises. It is kept as its own named row because the
		// scenario it documents, and the answer changing under it,
		// is what needs to survive the next change here, not that it
		// happens to share a config with another row today.
		{"no identity.wif or wallet", appModels, []row{
			{"GET", "/data?topic=probe:priced", true},
			{"GET", "/status", false},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := issuanceServer(t, tc.cfg)
			for _, r := range tc.rows {
				req := httptest.NewRequest(r.method, r.target, strings.NewReader("{}"))
				req.Host = "localhost"
				w := httptest.NewRecorder()
				srv.Handler().ServeHTTP(w, req)
				if got := w.Code == http.StatusPaymentRequired; got != r.challenged {
					t.Errorf("%s %s: status %d; want challenged %v", r.method, r.target, w.Code, r.challenged)
				}
			}
		})
	}
}
