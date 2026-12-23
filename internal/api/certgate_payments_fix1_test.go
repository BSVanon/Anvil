package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/certgate"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/relay"
)

// Item 2: the gate decides on the path the server's mux routes on, raw
// (escaped) form included, so an escaped segment cannot step around it.
func TestCertificateGateMatchesTheRoutedRawPath(t *testing.T) {
	h := newCertPaidHarness(t, certPaidOptions{
		paths:  []string{"/identity/{pubkey}", "/tx/{txid}/beef"},
		prices: map[string]int{"/identity/a/b": 5, "/tx/aa/bb/beef": 5},
	})
	for _, path := range []string{"/identity/a%2Fb", "/tx/aa%2Fbb/beef"} {
		if !h.srv.paymentCertificates.gates(httptest.NewRequest(http.MethodGet, path, nil)) {
			t.Errorf("%s is routed to a gated pattern but not gated", path)
		}
		w := newRecorderRequest(h.srv, path, nil)
		got := certPaidResponse{status: w.Code, header: w.Header(), body: w.Body.String()}
		requireCoded(t, got, http.StatusUnauthorized, "ERR_BRC31_REQUIRED")
		h.requireNoPaymentStep(t, got, 0, 0)
	}
}

// Item 4: the node operator's BRC-31 identity is exempt from the certificate
// step on every gated route, as on storage: relay as well as upload.
func TestCertificateGateExemptsTheOperatorEverywhere(t *testing.T) {
	stub := newRelayStub(t, relayReply(200, http.Header{"Content-Type": {"text/plain"}}, "ok"))
	srv, ts := newRelayServer(t, relay.Options{})
	member, _, _ := newKeyWallet(t)
	_, operatorHex, operator := newKeyWallet(t)
	srv.admin.replaceOperatorKeys([]string{operatorHex})
	srv.usePaymentCertificates(newPaymentCertificatePolicy(CertificateAdmission{
		Gate: apiCertificateGate(t, member), PaymentPaths: []string{"/relay/q"},
	}))
	if _, body := authRelay(t, operator, ts.URL, relayTestDestination, "hello", nil).envelope(t); body != "ok" || stub.count() != 1 {
		t.Fatalf("operator relay body %q, destination calls %d", body, stub.count())
	}
	_, _, stranger := newKeyWallet(t)
	authRelay(t, stranger, ts.URL, relayTestDestination, "hello", nil).codeIs(t, http.StatusForbidden, "ERR_CERTIFICATE_REQUIRED")

	f := newPaidStorageFixture(t, paidStorageRate)
	f.srv.usePaymentCertificates(newPaymentCertificatePolicy(CertificateAdmission{
		Gate: apiCertificateGate(t, member), PaymentPaths: []string{"/upload"},
	}))
	status, answer := storageAuthFetch(t, f, f.operator, http.MethodPost, "/upload", map[string]any{"fileSize": 4096, "retentionPeriod": 43200})
	if status != http.StatusOK || answer["uploadURL"] == nil {
		t.Fatalf("operator upload = %d %#v", status, answer)
	}
	if paid := f.wallet.internalized(); len(paid) != 0 {
		t.Fatalf("the operator's upload settled %v", paid)
	}
}

// countingStates answers every admission question with state and counts them.
type countingStates struct {
	state certgate.AdmissionState
	calls atomic.Int32
}

func (c *countingStates) AdmissionState(context.Context, string) certgate.AdmissionState {
	c.calls.Add(1)
	return c.state
}

// countingTransport counts the requests sent to one path.
type countingTransport struct {
	base http.RoundTripper
	path string
	sent atomic.Int32
}

func (c *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Path == c.path {
		c.sent.Add(1)
	}
	return c.base.RoundTrip(r)
}

// Item 5: storage and relay decide admission once per request, though the
// payment step they call checks it too.
func TestCertificateDecisionRunsOncePerRequest(t *testing.T) {
	t.Run("storage", func(t *testing.T) {
		f := newPaidStorageFixture(t, paidStorageRate)
		states := &countingStates{state: certgate.AdmissionCurrent}
		policy := newPaymentCertificatePolicy(CertificateAdmission{PaymentPaths: []string{"/upload"}})
		policy.states = states
		f.srv.usePaymentCertificates(policy)
		sent := &countingTransport{base: f.client.Transport, path: "/upload"}
		f.client = &http.Client{Transport: sent}
		status, answer := storageAuthFetch(t, f, payingClient(t, brc105BuiltValid), http.MethodPost, "/upload", map[string]any{"fileSize": 4096, "retentionPeriod": 43200})
		if status != http.StatusOK || len(f.wallet.internalized()) != 1 {
			t.Fatalf("paid upload = %d %#v", status, answer)
		}
		if calls, requests := states.calls.Load(), sent.sent.Load(); requests < 2 || calls != requests {
			t.Fatalf("%d upload requests (offer and payment) made %d admission decisions, want one each", requests, calls)
		}
	})
	t.Run("relay", func(t *testing.T) {
		rig := newRelayChannelRig(t, 10)
		states := &countingStates{state: certgate.AdmissionCurrent}
		policy := newPaymentCertificatePolicy(CertificateAdmission{PaymentPaths: []string{"/relay/q"}})
		policy.states = states
		rig.f.srv.usePaymentCertificates(policy)
		resp, body, err := rig.post(t, rig.channelHeaders(1, 5, 5))
		if err != nil || resp.StatusCode != http.StatusOK || rig.stub.count() != 1 {
			t.Fatalf("channel-paid relay: %v %v %s", resp, err, body)
		}
		if calls := states.calls.Load(); calls != 1 {
			t.Fatalf("one paid relay made %d admission decisions, want 1", calls)
		}
	})
}

// Items 1d and 8: the doctor row always carries the certificate-only fact,
// and ready is false when revocation_check's spend watcher or (strict)
// provider is unavailable.
func TestCertificatePaidDoctorReadiness(t *testing.T) {
	h := newCertPaidHarness(t, certPaidOptions{paths: []string{"/status"}, sendCerts: true, revocable: true})
	row := func() doctor.Result {
		t.Helper()
		rows := doctorCertificateRows(t, h.srv)
		if len(rows) != 1 {
			t.Fatalf("doctor rows = %+v", rows)
		}
		if rows[0].Summary != doctor.CertGatePaymentsSummary || !strings.Contains(rows[0].Summary, "every BRC-31 route") {
			t.Fatalf("doctor summary = %q", rows[0].Summary)
		}
		return rows[0]
	}
	requireReady := func(name string, ready, watcher, provider bool) {
		t.Helper()
		got := row()
		wantStatus := doctor.StatusOK
		if !ready {
			wantStatus = doctor.StatusFail
		}
		if got.Status != wantStatus || got.Fields["ready"] != ready || got.Fields["spend_watcher"] != watcher || got.Fields["revocation_provider"] != provider {
			t.Fatalf("%s: doctor row = %s %v", name, got.Status, got.Fields)
		}
	}
	requireReady("all sources up", true, true, true)

	h.watcher.set(false, errors.New("every provider failed"))
	requireCoded(t, h.fetchAfterRefusedCertificate(t, "/status"), http.StatusServiceUnavailable, "ERR_CERTIFICATE_CHECK_UNAVAILABLE")
	requireReady("strict check failing", false, true, false)
	h.watcher.set(false, nil)
	h.clock.advance(certgate.UncheckedRetryInterval)
	if retried := h.fetchAfterRefusedCertificate(t, "/status"); retried.status != http.StatusPaymentRequired {
		t.Fatalf("retry after the provider answered = %d %s", retried.status, retried.body)
	}
	requireReady("provider answering again", true, true, true)

	h.gate.SetSpendVerifier(nil)
	requireReady("no spend verifier", false, false, true)

	if rows := doctorCertificateRows(t, newCertPaidHarness(t, certPaidOptions{}).srv); len(rows) != 0 {
		t.Fatalf("paths empty added a doctor row: %+v", rows)
	}
}
