package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/certgate"
)

func requireCoded(t *testing.T, got certPaidResponse, status int, code string) {
	t.Helper()
	var body struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal([]byte(got.body), &body)
	if got.status != status || body.Code != code {
		t.Fatalf("answer = %d %s, want %d %s", got.status, got.body, status, code)
	}
}

// Rule 3: an admitted client is asked to pay and is served after paying.
func TestCertificatePaidRouteAdmitsThenSettles(t *testing.T) {
	h := newCertPaidHarness(t, certPaidOptions{paths: []string{"/status"}, sendCerts: true, revocable: true})
	got := h.fetch(t, "/status")
	if got.status != http.StatusOK || got.header.Get(headerBRC105Paid) != "5" {
		t.Fatalf("admitted paid request = %d paid=%q body %s", got.status, got.header.Get(headerBRC105Paid), got.body)
	}
	if h.creates.Load() != 1 || h.internalized.Load() != 1 {
		t.Fatalf("payment ran %d/%d times, want once", h.creates.Load(), h.internalized.Load())
	}
}

// Rule 4: an authenticated identity with no admission is refused with the
// requested set, before any payment challenge. Its certificate is unrevocable
// and the type does not allow that, so the gate refused it at the handshake.
func TestCertificatePaidRouteRequiresAdmission(t *testing.T) {
	h := newCertPaidHarness(t, certPaidOptions{paths: []string{"/status"}, sendCerts: true})
	got := h.fetchAfterRefusedCertificate(t, "/status")
	requireCoded(t, got, http.StatusForbidden, "ERR_CERTIFICATE_REQUIRED")
	h.requireNoPaymentStep(t, got, 0, 0)
	var body struct {
		Requested struct {
			Certifiers []string            `json:"certifiers"`
			Types      map[string][]string `json:"types"`
		} `json:"requestedCertificates"`
	}
	if err := json.Unmarshal([]byte(got.body), &body); err != nil || len(body.Requested.Certifiers) != 1 || len(body.Requested.Types) != 1 {
		t.Fatalf("refusal does not carry the requested set: %s", got.body)
	}
	for _, fields := range body.Requested.Types {
		if strings.Join(fields, ",") != "role" {
			t.Fatalf("requested fields = %v", fields)
		}
	}
	if strings.Contains(got.body, "member") {
		t.Fatal("a revealed field value reached a public answer")
	}
}

func TestCertificatePaidRouteRefusesRevokedCertificate(t *testing.T) {
	h := newCertPaidHarness(t, certPaidOptions{paths: []string{"/status"}, sendCerts: true, revocable: true})
	h.watcher.set(true, nil)
	got := h.fetchAfterRefusedCertificate(t, "/status")
	requireCoded(t, got, http.StatusForbidden, "ERR_CERTIFICATE_REVOKED")
	h.requireNoPaymentStep(t, got, 0, 0)
}

// Rule 4: a revocation check that cannot be made fails closed with 503 and
// Retry-After, before any payment step; the retry admits once it can be made.
func TestCertificatePaidRouteUnavailableCheckFailsClosed(t *testing.T) {
	h := newCertPaidHarness(t, certPaidOptions{paths: []string{"/status"}, sendCerts: true, revocable: true})
	h.watcher.set(false, errors.New("every provider failed"))
	got := h.fetchAfterRefusedCertificate(t, "/status")
	requireCoded(t, got, http.StatusServiceUnavailable, "ERR_CERTIFICATE_CHECK_UNAVAILABLE")
	if wire := h.wire.header(); wire.Get("Retry-After") != certificateCheckRetryAfter {
		t.Fatalf("Retry-After on the wire = %q", wire.Get("Retry-After"))
	}
	h.requireNoPaymentStep(t, got, 0, 0)

	// A retry before certgate.UncheckedRetryInterval is answered from the
	// record, with no provider call; the first one after it makes the check
	// again, and once it can be made the request reaches the payment step.
	h.watcher.set(false, nil)
	h.watcher.mu.Lock()
	checks := h.watcher.checks
	h.watcher.mu.Unlock()
	requireCoded(t, h.fetchAfterRefusedCertificate(t, "/status"), http.StatusServiceUnavailable, "ERR_CERTIFICATE_CHECK_UNAVAILABLE")
	h.watcher.mu.Lock()
	early := h.watcher.checks - checks
	h.watcher.mu.Unlock()
	if early != 0 {
		t.Fatalf("a retry inside the interval made %d provider checks", early)
	}
	h.clock.advance(certgate.UncheckedRetryInterval)
	if retried := h.fetchAfterRefusedCertificate(t, "/status"); retried.status != http.StatusPaymentRequired || retried.header.Get(headerBRC105Sats) != "5" {
		t.Fatalf("retry after the check recovered = %d %s", retried.status, retried.body)
	}
	if !h.gate.Admitted(t.Context(), h.identity) {
		t.Fatal("the recovered check did not admit")
	}

	// An admission due for its recheck while the check is unavailable is
	// refused the same way, for a client that paid before.
	if paid := h.fetch(t, "/status"); paid.status != http.StatusOK || paid.header.Get(headerBRC105Paid) != "5" {
		t.Fatalf("admitted paid request = %d %s", paid.status, paid.body)
	}
	h.clock.advance(2 * time.Hour)
	h.watcher.set(false, errors.New("every provider failed"))
	creates, internalized := h.creates.Load(), h.internalized.Load()
	got = h.fetch(t, "/status")
	requireCoded(t, got, http.StatusServiceUnavailable, "ERR_CERTIFICATE_CHECK_UNAVAILABLE")
	h.requireNoPaymentStep(t, got, creates, internalized)
}

// Rule 6: a revocation mid-session refuses the next request; a request that
// had already settled is served.
func TestCertificatePaidRouteRevocationMidSession(t *testing.T) {
	var h *certPaidHarness
	revokeDuringServe := false
	h = newCertPaidHarness(t, certPaidOptions{
		paths: []string{certPaidTestPath}, sendCerts: true, revocable: true,
		routes: map[string]http.HandlerFunc{certPaidTestPath: func(w http.ResponseWriter, r *http.Request) {
			if revokeDuringServe {
				h.revoke(t)
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("served"))
		}},
	})
	if got := h.fetch(t, certPaidTestPath); got.status != http.StatusOK || got.body != "served" {
		t.Fatalf("first paid request = %d %s", got.status, got.body)
	}
	revokeDuringServe = true
	if got := h.fetch(t, certPaidTestPath); got.status != http.StatusOK || got.body != "served" || got.header.Get(headerBRC105Paid) != "5" {
		t.Fatalf("a settled request revoked in flight was not served: %d %s", got.status, got.body)
	}
	revokeDuringServe = false
	creates, internalized := h.creates.Load(), h.internalized.Load()
	got := h.fetch(t, certPaidTestPath)
	requireCoded(t, got, http.StatusForbidden, "ERR_CERTIFICATE_REVOKED")
	h.requireNoPaymentStep(t, got, creates, internalized)
}

// An unauthenticated caller on a gated path gets the BRC-31 refusal the
// other BRC-31-required routes give (ERR_BRC31_REQUIRED), never a payment
// challenge, whatever payment headers it sends.
func TestCertificatePaidRouteUnauthenticatedGetsBRC31Refusal(t *testing.T) {
	h := newCertPaidHarness(t, certPaidOptions{paths: []string{"/status"}})
	for _, headers := range []map[string]string{nil, {HeaderBSVPayment: "00"}, {headerBRC121Sats: "5"}} {
		w := newRecorderRequest(h.srv, "/status", headers)
		got := certPaidResponse{status: w.Code, header: w.Header(), body: w.Body.String()}
		requireCoded(t, got, http.StatusUnauthorized, "ERR_BRC31_REQUIRED")
		h.requireNoPaymentStep(t, got, 0, 0)
	}
	// The operator token still bypasses payment and the certificate step.
	w := newRecorderRequest(h.srv, "/status", map[string]string{"X-Anvil-Auth": "token"})
	if w.Code != http.StatusOK {
		t.Fatalf("operator on a gated path = %d %s", w.Code, w.Body.String())
	}
}

// A gated route stays gated on a node that charges nothing.
func TestCertificateGatedRouteWithoutPaymentGate(t *testing.T) {
	h := newCertPaidHarness(t, certPaidOptions{paths: []string{"/status"}, prices: map[string]int{}, sendCerts: true})
	if h.srv.paymentGate != nil {
		t.Fatal("fixture has a payment gate")
	}
	requireCoded(t, h.plain(t, "/status"), http.StatusUnauthorized, "ERR_BRC31_REQUIRED")
	requireCoded(t, h.fetchAfterRefusedCertificate(t, "/status"), http.StatusForbidden, "ERR_CERTIFICATE_REQUIRED")
}

func TestCertificatePaidPolicyMatchesCatalogPaths(t *testing.T) {
	policy := newPaymentCertificatePolicy(CertificateAdmission{PaymentPaths: []string{"/tx/{txid}/beef", "/topics/one"}})
	for _, tc := range []struct {
		method, path string
		gated        bool
	}{
		{http.MethodGet, "/tx/" + strings.Repeat("a", 64) + "/beef", true},
		{http.MethodGet, "/topics/one", true},
		{http.MethodGet, "/topics/two", false},
		{http.MethodGet, "/status", false},
	} {
		r, _ := http.NewRequest(tc.method, "http://anvil.test"+tc.path, nil)
		if got := policy.gates(r); got != tc.gated {
			t.Errorf("%s %s gated = %v, want %v", tc.method, tc.path, got, tc.gated)
		}
	}
	for path, want := range map[string]bool{
		"/status": true, "/tx/{txid}/beef": true, "/topics/x": true, "/upload": true, "/relay/q": true,
		"/mesh/status": false, "/content/abc_0": false, "/.well-known/anvil": false, "/nowhere": false, "status": false,
	} {
		if got := CertificatePayablePath(path); got != want {
			t.Errorf("CertificatePayablePath(%q) = %v, want %v", path, got, want)
		}
	}
}
