package api

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/certgate"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/ordtrack/ordtracktest"
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/BSVanon/Anvil/internal/txrelay"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-sdk/wallet/testcertificates"
)

// Item 3: a private-home pin keeps its claim, but the paid-route decision
// ignores it. Paid once, pinned, two hours on with the provider down, a
// strict node answers 503 ERR_CERTIFICATE_CHECK_UNAVAILABLE with
// Retry-After, before any payment step.
func TestCertificatePinDoesNotMakeAPaidRequestCurrent(t *testing.T) {
	h := newCertPaidHarness(t, certPaidOptions{paths: []string{"/status"}, sendCerts: true, revocable: true})
	wire := &certWireCapture{base: http.DefaultTransport}
	h.client = authhttp.New(h.clientWallet, authhttp.WithHttpClient(&http.Client{Transport: wire}), authhttp.WithoutLogging())
	if paid := h.fetch(t, "/status"); paid.status != http.StatusOK || paid.header.Get(headerBRC105Paid) != "5" {
		t.Fatalf("admitted paid request = %d %s", paid.status, paid.body)
	}
	outpoint, ok := h.gate.AdmissionOutpoint(t.Context(), h.identity)
	if !ok {
		t.Fatal("no admission after the paid request")
	}
	if _, err := h.gate.PinAdmission(h.identity, outpoint); err != nil {
		t.Fatal(err)
	}
	h.clock.advance(2 * time.Hour)
	h.watcher.set(false, errors.New("every provider failed"))
	creates, internalized := h.creates.Load(), h.internalized.Load()
	got := h.fetch(t, "/status")
	requireCoded(t, got, http.StatusServiceUnavailable, "ERR_CERTIFICATE_CHECK_UNAVAILABLE")
	if after := wire.header().Get("Retry-After"); after != certificateCheckRetryAfter {
		t.Fatalf("Retry-After on the wire = %q", after)
	}
	h.requireNoPaymentStep(t, got, creates, internalized)
	if !h.gate.Admitted(t.Context(), h.identity) {
		t.Fatal("the private-home pin lost its claim")
	}
	if again := h.fetch(t, "/status"); again.status != http.StatusServiceUnavailable {
		t.Fatalf("a second paid request while pinned and unchecked = %d %s", again.status, again.body)
	}
	h.requireNoPaymentStep(t, got, creates, internalized)
}

// broadcastGateFor lists /broadcast in [certgate.payments] on srv.
func broadcastGateFor(t *testing.T, srv *Server) *certgate.Gate {
	t.Helper()
	someone, _ := ec.NewPrivateKey()
	gate, _ := revocableIdentityGate(t, someone.PubKey())
	srv.usePaymentCertificates(newPaymentCertificatePolicy(CertificateAdmission{Gate: gate, PaymentPaths: []string{"/broadcast"}}))
	return gate
}

func requireRecorderCoded(t *testing.T, rec interface {
	Result() *http.Response
}, status int, code string) {
	t.Helper()
	response := rec.Result()
	defer response.Body.Close()
	got, err := readStorageResult(response)
	if err != nil {
		t.Fatal(err)
	}
	requireCoded(t, certPaidResponse{status: got.status, header: got.header, body: got.body}, status, code)
}

// Item 5: with /broadcast listed, the free tip update is gated too: an
// unauthenticated one gets the standard 401 ERR_BRC31_REQUIRED and is not
// broadcast. The operator token stays exempt.
func TestCertificateGatedBroadcastGatesTheTipUpdate(t *testing.T) {
	f := newTipFixture(t, "test-token", 100)
	broadcastGateFor(t, f.srv)
	v1 := f.move(f.w, f.origin, 0, f.inscribed("v1"))
	beef := ordtracktest.AtomicBEEF(t, v1)
	requireRecorderCoded(t, post(f.srv, beef, nil), http.StatusUnauthorized, "ERR_BRC31_REQUIRED")
	if f.srv.broadcaster.Mempool().Has(v1.TxID().String()) {
		t.Fatal("a refused tip update was broadcast")
	}
	if stats := getStats(t, f.srv); stats["broadcast_tip_credential_used"] != 0 {
		t.Fatalf("tracking stats %v", stats)
	}
	if rec := post(f.srv, beef, map[string]string{"X-Anvil-Auth": "test-token"}); rec.Code != http.StatusOK {
		t.Fatalf("operator broadcast = %d %s", rec.Code, rec.Body.String())
	}
}

// Item 5: with /broadcast listed, an unauthenticated broadcast gets the
// standard 401 ERR_BRC31_REQUIRED whatever the price, with or without a
// configured operator token, and never reaches a payment step.
func TestCertificateGatedBroadcastRefusesUnauthenticatedAtAnyPrice(t *testing.T) {
	for _, c := range []struct {
		name  string
		token string
		price int
	}{
		{"price 0 with an operator token", "test-token", 0},
		{"price 5 with an operator token", "test-token", 5},
		{"price 0 without an operator token", "", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := tipServer(t, ordtracktest.NewChain(), c.token, c.price, storeRaw{ordtracktest.NewStore()})
			broadcastGateFor(t, srv)
			rec := post(srv, []byte("not a transaction"), nil)
			if rec.Header().Get(headerBRC105Sats) != "" || rec.Header().Get(headerBRC121Sats) != "" {
				t.Fatalf("a refused broadcast carries a payment offer: %v", rec.Header())
			}
			requireRecorderCoded(t, rec, http.StatusUnauthorized, "ERR_BRC31_REQUIRED")
		})
	}
}

// certifiedTipServer is the tip fixture's node with BRC-31 and /broadcast
// listed in [certgate.payments], and a client holding a valid certificate.
func certifiedTipServer(t *testing.T, f *tipFixture) (*Server, *authhttp.AuthFetch, *paidCertWatcher) {
	t.Helper()
	serverKey, serverIdentity, _ := newKeyWallet(t)
	nodeWallet := wallet.NewTestWallet(t, serverKey)
	certifier, _ := ec.NewPrivateKey()
	typeID, err := wallet.CertificateTypeFromString("anvil membership")
	if err != nil {
		t.Fatal(err)
	}
	typ := base64.StdEncoding.EncodeToString(typeID.Bytes())
	watcher := &paidCertWatcher{}
	gate, err := certgate.New(certgate.Config{
		Certifiers: []string{hex.EncodeToString(certifier.PubKey().Compressed())}, Types: []string{typ},
		RevealFields: map[string][]string{typ: {"role"}}, RevocationCheck: "strict", Recheck: time.Hour,
		Wallet: nodeWallet, Watcher: watcher,
	})
	if err != nil {
		t.Fatal(err)
	}
	hs, err := headers.NewTestStore(filepath.Join(t.TempDir(), "headers"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hs.Close() })
	ps, err := spv.NewProofStore(filepath.Join(t.TempDir(), "proofs"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ps.Close() })
	srv := NewServer(ServerConfig{
		HeaderStore: hs, ProofStore: ps,
		Validator: spv.NewValidator(f.chain), Broadcaster: txrelay.NewBroadcaster(txrelay.NewMempool(), nil, quietLog),
		AuthToken: "test-token", Logger: quietLog, TrustProxy: true, P2PTxSource: storeRaw{f.store},
		Wallet: nodeWallet, IdentityPub: serverIdentity, DataDir: t.TempDir(),
		CertificateGate: CertificateAdmission{Gate: gate, PaymentPaths: []string{"/broadcast"}},
	})
	t.Cleanup(srv.Close)
	srv.SetTipCredential(f.cred, f.tr.Stats)
	srv.broadcaster.SetObserver(f.tr.NoteBroadcast)

	clientKey, _ := ec.NewPrivateKey()
	payWallet := wallet.NewTestWallet(t, clientKey)
	certificateWallet := wallet.NewTestWallet(t, clientKey)
	manager := testcertificates.NewManager(t, certificateWallet)
	issued := manager.CertificateForTest().WithType("anvil membership").WithFieldValue("role", "member").IssueWithCertifier(certifier)
	makeCertificateRevocable(t, issued, certifier)
	client := authhttp.New(certificateClientWallet{Interface: payWallet, certificates: certificateWallet},
		authhttp.WithHttpClient(&http.Client{Transport: adminHandlerTransport{handler: srv.Handler()}}), authhttp.WithoutLogging())
	return srv, client, watcher
}

// Item 5: an admitted BRC-31 caller still has the free tip update on a
// listed /broadcast; it reaches it only after the certificate decision.
func TestCertificateGatedBroadcastServesAnAdmittedTipUpdate(t *testing.T) {
	f := newTipFixture(t, "test-token", 0)
	srv, client, _ := certifiedTipServer(t, f)
	v1 := f.move(f.w, f.origin, 0, f.inscribed("v1"))
	response, err := client.Fetch(t.Context(), "https://anvil.test/broadcast", &authhttp.SimplifiedFetchRequestOptions{
		Method: http.MethodPost, Body: ordtracktest.AtomicBEEF(t, v1),
		Headers: map[string]string{"Content-Type": "application/octet-stream"},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := readStorageResult(response)
	if err != nil {
		t.Fatal(err)
	}
	if got.status != http.StatusOK {
		t.Fatalf("admitted tip update = %d %s", got.status, got.body)
	}
	if !srv.broadcaster.Mempool().Has(v1.TxID().String()) {
		t.Fatal("the admitted tip update was not broadcast")
	}
	if stats := srv.trackingStats(); stats["broadcast_tip_credential_used"] != 1 {
		t.Fatalf("tracking stats %v", stats)
	}
}
