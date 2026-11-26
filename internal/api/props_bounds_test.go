package api

import (
	"bytes"
	"net/http"
	"strings"
	"testing"
)

// TestBoundsPropertyPaymentHeadersAreRefusedBeforeDecode: an oversized
// payment header is refused by its length, before anything decodes it. A
// third kind, "proof", predated the removed X402-Proof scheme: that header
// is never decoded at all now, however large, so there is nothing left to
// bound here — any non-empty value just gets the fixed 402 that names it
// unavailable (payment.go), not this 431.
func TestBoundsPropertyPaymentHeadersAreRefusedBeforeDecode(t *testing.T) {
	for _, kind := range []string{"direct", "brc121"} {
		t.Run(kind, func(t *testing.T) {
			value := strings.Repeat("x", maxPaymentHeaderBytes+1)
			if kind == "brc121" {
				f := newBRC121Fix(t, 100)
				srv := testServer(t)
				srv.paymentGate = f.pg
				rebuildRoutes(srv)
				headers := f.payment(t, 100, brc121Pay{})
				headers[headerBRC121Beef] = value
				w := getWithHeaders(srv, "/stats", headers)
				if w.Code != http.StatusPaymentRequired || f.arc.calls.Load() != 0 {
					t.Fatalf("oversized BRC-121 header = %d %s, ARC calls %d", w.Code, w.Body.String(), f.arc.calls.Load())
				}
				return
			}
			usePaymentTransport(t, func(r *http.Request) (*http.Response, error) {
				return arcJSONResponse(t, r, "SEEN_ON_NETWORK"), nil
			})
			srv := testServerWithPaymentGate(t, 100)
			srv.paymentGate.arcClient = usePaymentTransport(t, func(r *http.Request) (*http.Response, error) {
				return arcJSONResponse(t, r, "SEEN_ON_NETWORK"), nil
			})
			w := getWithHeaders(srv, "/stats", map[string]string{HeaderBSVPayment: value})
			if w.Code != http.StatusRequestHeaderFieldsTooLarge {
				t.Fatalf("oversized %s header = %d %s", kind, w.Code, w.Body.String())
			}
		})
	}
}

// TestBoundsPropertyPaymentBodiesAreBounded. A "challenge body" row predated
// the removed X402-Proof scheme: the payment gate read a request's body only
// to hash it for that scheme's challenge binding, so it carried its own
// body-size cap (payment_bodyread.go, since removed with the scheme). The
// gate reads no body on any surviving path; a route's own body, such as a
// published envelope's, is still bounded by that route's own cap.
func TestBoundsPropertyPaymentBodiesAreBounded(t *testing.T) {
	rows := []struct {
		name  string
		setup func(*testing.T) *Server
		size  int
		want  int
	}{
		{"signed envelope body", func(t *testing.T) *Server { return testServer(t) }, int(maxSignedEnvelopeBody) + 1, http.StatusBadRequest},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			srv := row.setup(t)
			w := serveRouteCase(srv, pricedRouteCase{method: http.MethodPost, path: "/data", body: bytes.Repeat([]byte{'x'}, row.size)}, nil)
			if w.Code != row.want {
				t.Fatalf("oversized body = %d %s", w.Code, w.Body.String())
			}
		})
	}
}

// TestBoundsPropertyConcurrentReadsAndDecodesShareLimits. A "body read"
// subtest predated the removed X402-Proof scheme and its body-read permit
// pool (payment_bodyread.go, since removed with the scheme): the gate reads
// no body on any surviving path, so there is no longer a shared read pool to
// exhaust here.
func TestBoundsPropertyConcurrentReadsAndDecodesShareLimits(t *testing.T) {
	t.Run("direct decode", func(t *testing.T) {
		old := directPaymentSubmitSlots
		directPaymentSubmitSlots = make(chan struct{}, 1)
		directPaymentSubmitSlots <- struct{}{}
		t.Cleanup(func() { directPaymentSubmitSlots = old })
		srv := testServerWithPaymentGate(t, 100)
		srv.paymentGate.arcClient = usePaymentTransport(t, func(r *http.Request) (*http.Response, error) {
			return arcJSONResponse(t, r, "SEEN_ON_NETWORK"), nil
		})
		w := getWithHeaders(srv, "/stats", map[string]string{HeaderBSVPayment: "not-a-transaction"})
		if w.Code != http.StatusServiceUnavailable || codeOf(t, w) != codeDirectPaymentBusy {
			t.Fatalf("full decode pool = %d %s", w.Code, w.Body.String())
		}
	})
}
