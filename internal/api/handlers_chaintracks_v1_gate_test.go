package api

import (
	"net/http"
	"testing"
)

// The v1 completion routes stay off the payment gate on a priced node.
func TestChaintracksV1ExtraPublicUnderPaymentGate(t *testing.T) {
	srv := testServer(t)
	srv.paymentGate = NewPaymentGate(PaymentGateConfig{PriceSats: 100, PayeeScriptHex: testPayeeScript(t)})
	srv.mux = http.NewServeMux()
	srv.routes()
	for _, path := range []string{"/getChain", "/getInfo", "/findChainTipHeaderHex", "/findChainTipHashHex", "/getHeaders?height=0&count=1"} {
		if code, resp := fetchChaintracks(t, srv, path); code != http.StatusOK || resp["status"] != "success" {
			t.Fatalf("%s under payment gate: %d %#v", path, code, resp)
		}
	}
}
