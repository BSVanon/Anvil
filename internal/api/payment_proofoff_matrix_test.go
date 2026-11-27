package api

import (
	"net/http"
	"strings"
	"testing"
)

// TestProofHeaderNeverPaysAnyPricedRoute restores, in trimmed form, the
// route matrix payment_proofoff_matrix_test.go ran before the X402-Proof
// scheme was removed. The original fixture (a noProofScheme switch plus a
// countingProvider that counted challenge mints) is gone along with the
// scheme it toggled, so there is nothing left to restore there — what
// remains worth pinning is that an X402-Proof header, in any shape, through
// every priced route (pricedRouteCases, props_route_credentials_test.go) and
// srv.Handler() exactly as a client reaches it, never buys anything: no
// X402-Receipt, no ARC call, and the route's own handler never runs.
//
// This is srv.Handler() end to end, not the unit-level Middleware-wrapping-
// a-fake-handler goldens in payment_x402proof_golden_test.go: it is the only
// coverage that would catch a route wired to skip the gate.
//
// "The handler never ran" is not a flag this test can read off any of these
// production handlers directly. It is proven by the response instead: only
// issueDirectPaymentOffer's branch for a dead or absent credential answers
// 402 with codeProofPaymentUnavailable (payment.go, Middleware's final
// line), and no priced route's own handler can produce that code — so
// seeing it (or, for the few routes a different credential gate answers
// first, that gate's own 401) on every row is the handler never having run.
func TestProofHeaderNeverPaysAnyPricedRoute(t *testing.T) {
	validPayment := signedEFPaying(t, paidOut{testPayeeScript(t), 100})
	for _, tc := range []struct {
		name  string
		proof string
		also  string // also carry a valid X-Bsv-Payment alongside the proof header
	}{
		{name: "proof alone", proof: "not-a-real-proof"},
		{name: "proof malformed", proof: strings.Repeat("not-base64-or-hex!@#", 20)},
		{name: "proof alongside a valid X-Bsv-Payment", proof: "not-a-real-proof", also: validPayment},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, row := range pricedRouteCases() {
				t.Run(row.name, func(t *testing.T) {
					var arcCalls int
					srv := testServerWithPaymentGate(t, 100)
					// A working ARC client, counting calls, so "zero ARC
					// calls" is a real check: with no client configured at
					// all, it would pass vacuously no matter what the gate did.
					srv.paymentGate.arcClient = usePaymentTransport(t, func(r *http.Request) (*http.Response, error) {
						arcCalls++
						return arcJSONResponse(t, r, "SEEN_ON_NETWORK"), nil
					})

					headers := map[string]string{HeaderX402Proof: tc.proof}
					if tc.also != "" {
						headers[HeaderBSVPayment] = tc.also
					}
					w := serveRouteCase(srv, row, headers)

					switch w.Code {
					case http.StatusPaymentRequired:
						if code := codeOf(t, w); code != codeProofPaymentUnavailable {
							t.Fatalf("got code %q, want %s: %s", code, codeProofPaymentUnavailable, w.Body.String())
						}
					case http.StatusUnauthorized:
						// this route's own credential gate answered first, same as with no headers at all.
					default:
						t.Fatalf("status = %d, want 402 (%s) or 401: %s", w.Code, codeProofPaymentUnavailable, w.Body.String())
					}
					if w.Header().Get(HeaderX402Receipt) != "" {
						t.Fatal("got an X402-Receipt for a request carrying X402-Proof")
					}
					if arcCalls != 0 {
						t.Fatalf("ARC was called %d times for a request carrying X402-Proof", arcCalls)
					}
				})
			}
		})
	}
}
