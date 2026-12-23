package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/certgate"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/bsv-blockchain/go-sdk/auth"
	"github.com/bsv-blockchain/go-sdk/auth/authpayload"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-sdk/wallet/testcertificates"
)

// paidCertWatcher is a controllable spend watcher for the certificate gate.
type paidCertWatcher struct {
	mu      sync.Mutex
	spent   bool
	err     error
	checks  int
	onSpent func(string, string)
}

func (w *paidCertWatcher) Check(context.Context, string) (bool, string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.checks++
	return w.spent, "", w.err
}
func (w *paidCertWatcher) Watch(string, string) error { return nil }
func (w *paidCertWatcher) Unwatch(string, string)     {}
func (w *paidCertWatcher) OnSpent(_ string, fn func(string, string)) {
	w.mu.Lock()
	w.onSpent = fn
	w.mu.Unlock()
}

func (w *paidCertWatcher) set(spent bool, err error) {
	w.mu.Lock()
	w.spent, w.err = spent, err
	w.mu.Unlock()
}

type paidCertClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *paidCertClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *paidCertClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type certPaidOptions struct {
	paths         []string
	revocable     bool
	allowSentinel bool
	sendCerts     bool
	routes        map[string]http.HandlerFunc // extra openRead routes, GET path -> handler
	prices        map[string]int
	requireSender bool
	// certificateWait is api.brc31_certificate_wait; zero is 300ms.
	certificateWait time.Duration
	// spendWatcher and outpoint, when set, replace the controllable watcher
	// and the fixed revocation outpoint (the regtest uses a real one).
	spendWatcher certgate.SpendWatcher
	outpoint     *transaction.Outpoint
}

type certPaidHarness struct {
	srv          *Server
	ts           *httptest.Server
	gate         *certgate.Gate
	watcher      *paidCertWatcher
	clock        *paidCertClock
	client       *authhttp.AuthFetch
	clientWallet wallet.Interface
	identity     string
	creates      atomic.Int32
	internalized atomic.Int32
	peer         *auth.Peer
	wire         *certWireCapture
	requests     byte
}

// certWireCapture keeps the last HTTP response's headers as sent on the
// wire: headers outside the BRC-104 signed set, such as Retry-After, are
// there and not in the signed payload.
type certWireCapture struct {
	base http.RoundTripper
	mu   sync.Mutex
	last http.Header
}

func (c *certWireCapture) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := c.base.RoundTrip(r)
	if err == nil {
		c.mu.Lock()
		c.last = resp.Header.Clone()
		c.mu.Unlock()
	}
	return resp, err
}

func (c *certWireCapture) header() http.Header {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.last.Clone()
}

const certPaidTestPath = "/cert-paid-test"

// newCertPaidHarness builds a full server: BRC-31, a certificate gate on a
// controllable watcher and clock, BRC-105 payments priced only on the paths
// in prices (default /status and the test path at 5 sats), and an AuthFetch
// client whose wallet holds one issued certificate when sendCerts is set.
func newCertPaidHarness(t *testing.T, opts certPaidOptions) *certPaidHarness {
	t.Helper()
	h := &certPaidHarness{watcher: &paidCertWatcher{}, clock: &paidCertClock{now: time.Unix(1_800_000_000, 0)}}
	serverKey, serverIdentity, _ := newKeyWallet(t)
	nodeWallet := wallet.NewTestWallet(t, serverKey)
	nodeWallet.OnInternalizeAction().Do(func(context.Context, wallet.InternalizeActionArgs, string) (*wallet.InternalizeActionResult, error) {
		h.internalized.Add(1)
		return &wallet.InternalizeActionResult{Accepted: true}, nil
	})
	certifier, _ := ec.NewPrivateKey()
	typeID, err := wallet.CertificateTypeFromString("anvil membership")
	if err != nil {
		t.Fatal(err)
	}
	typeBase64 := base64.StdEncoding.EncodeToString(typeID.Bytes())
	var watcher certgate.SpendWatcher = h.watcher
	if opts.spendWatcher != nil {
		watcher = opts.spendWatcher
	}
	h.gate, err = certgate.New(certgate.Config{
		Certifiers: []string{hex.EncodeToString(certifier.PubKey().Compressed())}, Types: []string{typeBase64},
		RevealFields: map[string][]string{typeBase64: {"role"}}, AllowUnrevocable: map[string]bool{typeBase64: opts.allowSentinel},
		RevocationCheck: "strict", Recheck: time.Hour, Wallet: nodeWallet, Watcher: watcher, Now: h.clock.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	// A node always installs the spend verifier (cmd/anvil/certgate_wire.go);
	// this one confirms no spend until revoke replaces it.
	h.gate.SetSpendVerifier(func(context.Context, string, string) (int, error) { return 0, errors.New("no verified spend") })
	prices := opts.prices
	if prices == nil {
		prices = map[string]int{"/status": 5, certPaidTestPath: 5}
	}
	hs, err := headers.NewTestStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hs.Close() })
	wait := opts.certificateWait
	if wait == 0 {
		wait = 300 * time.Millisecond
	}
	h.srv = NewServer(withEarnings(t, ServerConfig{
		HeaderStore: hs, EndpointPrices: prices, PayeeScriptHex: testPayeeScript(t), Wallet: nodeWallet,
		IdentityPub: serverIdentity, DataDir: t.TempDir(), AuthToken: "token",
		BRC31CertificateWait: wait,
		CertificateGate:      CertificateAdmission{Gate: h.gate, RequireSender: opts.requireSender, PaymentPaths: opts.paths},
	}))
	t.Cleanup(h.srv.Close)
	for path, handler := range opts.routes {
		h.srv.mux.HandleFunc("GET "+path, h.srv.openRead(handler))
	}
	h.ts = httptest.NewServer(h.srv.Handler())
	t.Cleanup(h.ts.Close)

	clientKey, _ := ec.NewPrivateKey()
	h.identity = hex.EncodeToString(clientKey.PubKey().Compressed())
	payWallet := wallet.NewTestWallet(t, clientKey)
	payWallet.OnCreateAction().Do(func(_ context.Context, args wallet.CreateActionArgs, _ string) (*wallet.CreateActionResult, error) {
		h.creates.Add(1)
		return brc105RequestedPayment(t, args), nil
	})
	h.clientWallet = payWallet
	if opts.sendCerts {
		certificateWallet := wallet.NewTestWallet(t, clientKey)
		manager := testcertificates.NewManager(t, certificateWallet)
		issued := manager.CertificateForTest().WithType("anvil membership").WithFieldValue("role", "member").IssueWithCertifier(certifier)
		if opts.outpoint != nil {
			makeCertificateRevocableAt(t, issued, certifier, opts.outpoint)
		} else if opts.revocable {
			makeCertificateRevocable(t, issued, certifier)
		}
		h.clientWallet = certificateClientWallet{Interface: payWallet, certificates: certificateWallet}
	}
	h.client = authhttp.New(h.clientWallet, authhttp.WithoutLogging())
	return h
}

type certPaidResponse struct {
	status int
	header http.Header
	body   string
}

func (h *certPaidHarness) fetch(t *testing.T, path string) certPaidResponse {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	resp, err := h.client.Fetch(ctx, h.ts.URL+path, &authhttp.SimplifiedFetchRequestOptions{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("fetch %s: %v", path, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return certPaidResponse{status: resp.StatusCode, header: resp.Header.Clone(), body: string(body)}
}

func (h *certPaidHarness) plain(t *testing.T, path string) certPaidResponse {
	t.Helper()
	w := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	return certPaidResponse{status: w.Code, header: w.Header().Clone(), body: w.Body.String()}
}

// revoke fires a verified spend of the certificate's revocation outpoint, as
// the spend watcher does, and waits for the gate to remove the admission.
func (h *certPaidHarness) revoke(t *testing.T) {
	t.Helper()
	done := make(chan struct{}, 1)
	h.gate.OnRevoke("cert-paid-test", func(string) { done <- struct{}{} })
	h.gate.SetSpendVerifier(func(context.Context, string, string) (int, error) { return 0, nil })
	h.watcher.mu.Lock()
	onSpent := h.watcher.onSpent
	h.watcher.mu.Unlock()
	onSpent((&transaction.Outpoint{Txid: chainhash.Hash{1}, Index: 0}).String(), "spender")
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the verified spend did not revoke the admission")
	}
}

// requireNoPaymentStep checks a refusal carried no payment offer and that
// nothing was paid or settled.
func (h *certPaidHarness) requireNoPaymentStep(t *testing.T, got certPaidResponse, creates, internalized int32) {
	t.Helper()
	if got.status == http.StatusPaymentRequired {
		t.Fatalf("a refused request was sent a payment challenge: %s", got.body)
	}
	for _, name := range []string{headerBRC105Sats, headerBRC105Prefix, headerBRC121Sats, headerBRC105Paid} {
		if got.header.Get(name) != "" {
			t.Fatalf("a refused request carries payment header %s=%q", name, got.header.Get(name))
		}
	}
	if h.creates.Load() != creates || h.internalized.Load() != internalized {
		t.Fatalf("payment step ran: client createAction %d (want %d), node internalize %d (want %d)",
			h.creates.Load(), creates, h.internalized.Load(), internalized)
	}
}

func newRecorderRequest(srv *Server, path string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	return w
}

// fetchAfterRefusedCertificate is a BRC-31 peer whose certificate the gate
// refuses during the handshake: that first exchange fails, the session it
// opened is authenticated, and the next request on it reaches the route,
// which answers with the refusal's own code.
func (h *certPaidHarness) fetchAfterRefusedCertificate(t *testing.T, path string) certPaidResponse {
	t.Helper()
	if h.peer == nil {
		client := newPipeHTTPClient(t, h.srv.Handler())
		h.wire = &certWireCapture{base: client.Transport}
		client.Transport = h.wire
		transport := newCertificateHTTPTransport(t, client)
		h.peer = auth.NewPeer(&auth.PeerOptions{Wallet: h.clientWallet, Transport: transport})
	}
	for attempt := 0; attempt < 2; attempt++ {
		h.requests++
		resp, err := peerGet(t.Context(), h.peer, path, h.requests)
		if err != nil {
			continue
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return certPaidResponse{status: resp.StatusCode, header: resp.Header.Clone(), body: string(body)}
	}
	t.Fatalf("no answer on the peer's session for %s", path)
	return certPaidResponse{}
}

func peerGet(ctx context.Context, peer *auth.Peer, path string, n byte) (*http.Response, error) {
	requestID := bytes.Repeat([]byte{n}, 32)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://anvil.test"+path, nil)
	if err != nil {
		return nil, err
	}
	payload, err := authpayload.FromHTTPRequest(requestID, req)
	if err != nil {
		return nil, err
	}
	responses := make(chan *http.Response, 1)
	listener := peer.ListenForGeneralMessages(func(_ context.Context, sender *ec.PublicKey, responsePayload []byte) error {
		gotID, response, parseErr := authpayload.ToHTTPResponse(responsePayload, authpayload.WithSenderPublicKey(sender))
		if parseErr == nil && bytes.Equal(gotID, requestID) {
			responses <- response
		}
		return parseErr
	})
	defer peer.StopListeningForGeneralMessages(listener)
	if err := peer.ToPeer(ctx, payload, nil, 5000); err != nil {
		return nil, err
	}
	select {
	case response := <-responses:
		return response, nil
	case <-time.After(5 * time.Second):
		return nil, errors.New("authenticated response was not delivered")
	}
}

// makeCertificateRevocableAt is makeCertificateRevocable with the given
// revocation outpoint, signed again by the certifier.
func makeCertificateRevocableAt(t *testing.T, issued testcertificates.IssuedCertificate, certifier *ec.PrivateKey, outpoint *transaction.Outpoint) {
	t.Helper()
	certifierWallet, err := wallet.NewCompletedProtoWallet(certifier)
	if err != nil {
		t.Fatal(err)
	}
	issued.MasterCert.Certificate.RevocationOutpoint = outpoint
	issued.MasterCert.Certificate.Signature = nil
	if err := issued.MasterCert.Certificate.Sign(t.Context(), certifierWallet); err != nil {
		t.Fatal(err)
	}
	walletCert, err := issued.MasterCert.Certificate.ToWalletCertificate()
	if err != nil {
		t.Fatal(err)
	}
	*issued.WalletCert = *walletCert
}
