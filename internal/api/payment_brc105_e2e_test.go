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
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-bsv-middleware/pkg/middleware"
	"github.com/bsv-blockchain/go-sdk/auth"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

type brc105CaptureTransport struct {
	base  http.RoundTripper
	mu    sync.Mutex
	last  string
	offer http.Header
}

func (c *brc105CaptureTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if payment := r.Header.Get(HeaderBSVPayment); payment != "" {
		c.mu.Lock()
		c.last = payment
		c.mu.Unlock()
	}
	resp, err := c.base.RoundTrip(r)
	if err == nil && resp.StatusCode == http.StatusPaymentRequired {
		c.mu.Lock()
		c.offer = resp.Header.Clone()
		c.mu.Unlock()
	}
	return resp, err
}

func (c *brc105CaptureTransport) payment() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.last
}

func (c *brc105CaptureTransport) challenge() http.Header {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.offer.Clone()
}

func newBRC105Harness(t *testing.T, nodeWallet wallet.Interface, dataDir string, runs *atomic.Int32) (*PaymentGate, *httptest.Server) {
	t.Helper()
	gate := NewPaymentGate(PaymentGateConfig{
		PriceSats: 10, PayeeScriptHex: testPayeeScript(t), Wallet: nodeWallet, DataDir: dataDir,
	})
	if gate == nil || gate.brc105 == nil {
		t.Fatal("BRC-105 gate was not enabled")
	}
	authMW := middleware.NewAuth(nodeWallet,
		middleware.WithAuthAllowUnauthenticated(),
		middleware.WithAuthSessionManager(auth.NewSessionManager()),
	)
	handler := gate.Middleware(func(w http.ResponseWriter, r *http.Request) {
		payment, err := parseBRC105Payment(r.Header.Get(HeaderBSVPayment))
		if err != nil {
			t.Errorf("paid handler received invalid payment: %v", err)
		} else {
			parsed, parseErr := parseBRC121BEEF(payment.Transaction)
			if parseErr != nil || parsed.Subject == nil {
				t.Errorf("paid handler received invalid transaction: %v", parseErr)
			} else if state := gate.claimDirectReplay(*parsed.Subject); state != replayAccepted {
				t.Errorf("transaction was not recorded before handler: %v", state)
			}
			if err := gate.brc105.prefixes.claim(payment.DerivationPrefix, "", parsed.Subject.String()); !errors.Is(err, errBRC105PrefixUsed) {
				t.Errorf("prefix was not consumed before handler: %v", err)
			}
		}
		runs.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("paid"))
	})
	return gate, httptest.NewServer(authMW.HTTPHandler(http.HandlerFunc(handler)))
}

func TestBRC105AuthFetchPaysOnceAndReplaySurvivesRestart(t *testing.T) {
	serverKey, _, _ := newKeyWallet(t)
	nodeWallet := wallet.NewTestWallet(t, serverKey)
	var internalized atomic.Int32
	nodeWallet.OnInternalizeAction().
		Expect(func(_ context.Context, args wallet.InternalizeActionArgs, originator string) {
			if originator != "paymentMiddleware" || len(args.Outputs) != 1 {
				t.Errorf("internalize originator=%q outputs=%d", originator, len(args.Outputs))
			}
			internalized.Add(1)
		}).
		ReturnSuccess(&wallet.InternalizeActionResult{Accepted: true})

	clientWallet := wallet.NewTestWalletForRandomKey(t)
	clientIdentity, err := clientWallet.GetPublicKey(t.Context(), wallet.GetPublicKeyArgs{IdentityKey: true}, "privacy-test")
	if err != nil {
		t.Fatal(err)
	}
	var firstPayment *wallet.CreateActionResult
	createCalls := 0
	clientWallet.OnCreateAction().
		Expect(func(_ context.Context, args wallet.CreateActionArgs, originator string) {
			if originator != "auth-payment" || len(args.Outputs) != 1 || args.Outputs[0].Satoshis != 10 {
				t.Errorf("create action originator=%q outputs=%v", originator, args.Outputs)
			}
		}).
		Do(func(_ context.Context, args wallet.CreateActionArgs, _ string) (*wallet.CreateActionResult, error) {
			createCalls++
			if createCalls == 3 || createCalls == 5 {
				return &wallet.CreateActionResult{Tx: append([]byte(nil), firstPayment.Tx...)}, nil
			}
			created := brc105RequestedPayment(t, args)
			if firstPayment == nil {
				firstPayment = &wallet.CreateActionResult{Tx: append([]byte(nil), created.Tx...)}
			}
			return created, nil
		})

	dataDir := t.TempDir()
	var runs atomic.Int32
	gate, server := newBRC105Harness(t, nodeWallet, dataDir, &runs)
	// A minimal offer-only BRC-121 gate proves the same 402 carries both
	// protocols. It is cleared before close because no journal/sweeper is open.
	gate.brc121 = &brc121Gate{server: "brc121-server"}
	capture := &brc105CaptureTransport{base: http.DefaultTransport}
	client := authhttp.New(clientWallet,
		authhttp.WithHttpClient(&http.Client{Transport: capture}),
		authhttp.WithoutLogging(),
	)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	resp, err := client.Fetch(ctx, server.URL+"/paid", &authhttp.SimplifiedFetchRequestOptions{Method: http.MethodGet})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "paid" || resp.Header.Get(headerBRC105Paid) != "10" {
		t.Fatalf("paid response: %d %q paid=%q", resp.StatusCode, body, resp.Header.Get(headerBRC105Paid))
	}
	offer := capture.challenge()
	if offer.Get(headerBRC105Version) != "1.0" || offer.Get(headerBRC105Sats) != "10" || offer.Get(headerBRC105Prefix) == "" {
		t.Fatalf("BRC-105 offer headers: %v", offer)
	}
	if offer.Get(headerBRC121Sats) != "10" || offer.Get(headerBRC121Server) != "brc121-server" {
		t.Fatalf("BRC-121 headers missing beside BRC-105: %v", offer)
	}
	payment := capture.payment()
	if payment == "" || runs.Load() != 1 || internalized.Load() != 1 {
		t.Fatalf("payment=%t handler=%d internalized=%d", payment != "", runs.Load(), internalized.Load())
	}
	paidEnvelope, err := parseBRC105Payment(payment)
	if err != nil {
		t.Fatal(err)
	}
	paidPayment, err := parseBRC121BEEF(paidEnvelope.Transaction)
	if err != nil {
		t.Fatal(err)
	}
	assertPaymentHasOneP2PKHOutput(t, paidPayment.Tx)
	assertTreeOmitsPublicKey(t, dataDir, clientIdentity.PublicKey)
	malformed, err := client.Fetch(ctx, server.URL+"/paid", &authhttp.SimplifiedFetchRequestOptions{
		Method: http.MethodGet, Headers: map[string]string{HeaderBSVPayment: `{"derivationPrefix":"missing"}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	malformedBody, _ := io.ReadAll(malformed.Body)
	_ = malformed.Body.Close()
	if malformed.StatusCode != http.StatusBadRequest || !strings.Contains(string(malformedBody), "ERR_MALFORMED_PAYMENT") {
		t.Fatalf("malformed BRC-105 fell through: status=%d body=%q", malformed.StatusCode, malformedBody)
	}

	replay, err := client.Fetch(ctx, server.URL+"/paid", &authhttp.SimplifiedFetchRequestOptions{
		Method: http.MethodGet, Headers: map[string]string{HeaderBSVPayment: payment},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = replay.Body.Close()
	if replay.StatusCode != http.StatusBadRequest || runs.Load() != 1 || internalized.Load() != 1 {
		t.Fatalf("live replay: status=%d handler=%d internalized=%d", replay.StatusCode, runs.Load(), internalized.Load())
	}
	txReplay, err := client.Fetch(ctx, server.URL+"/paid", &authhttp.SimplifiedFetchRequestOptions{Method: http.MethodGet})
	if err != nil {
		t.Fatal(err)
	}
	_ = txReplay.Body.Close()
	if txReplay.StatusCode != http.StatusOK || runs.Load() != 2 || internalized.Load() != 2 {
		t.Fatalf("fresh-prefix payment: status=%d handler=%d internalized=%d", txReplay.StatusCode, runs.Load(), internalized.Load())
	}
	reusedTx, err := client.Fetch(ctx, server.URL+"/paid", &authhttp.SimplifiedFetchRequestOptions{Method: http.MethodGet})
	if err != nil {
		t.Fatal(err)
	}
	reusedBody, _ := io.ReadAll(reusedTx.Body)
	_ = reusedTx.Body.Close()
	originalPayment, originalErr := parseBRC105Payment(payment)
	reusedPayment, reusedErr := parseBRC105Payment(capture.payment())
	if originalErr != nil || reusedErr != nil ||
		!bytes.Equal(originalPayment.Transaction, reusedPayment.Transaction) ||
		originalPayment.DerivationPrefix == reusedPayment.DerivationPrefix {
		t.Fatalf("reuse case did not present the same transaction with a fresh prefix: original=%v reused=%v", originalErr, reusedErr)
	}
	if (reusedTx.StatusCode != http.StatusBadRequest && reusedTx.StatusCode != http.StatusConflict) ||
		!strings.Contains(string(reusedBody), "ERR_PAYMENT_FAILED") || runs.Load() != 2 || internalized.Load() != 2 {
		t.Fatalf("same tx with fresh prefix: status=%d body=%q handler=%d internalized=%d",
			reusedTx.StatusCode, reusedBody, runs.Load(), internalized.Load())
	}

	server.Close()
	gate.brc121 = nil
	gate.close()
	restartedGate, restartedServer := newBRC105Harness(t, nodeWallet, dataDir, &runs)
	defer restartedGate.close()
	defer restartedServer.Close()
	restartedCapture := &brc105CaptureTransport{base: http.DefaultTransport}
	restartedClient := authhttp.New(clientWallet,
		authhttp.WithHttpClient(&http.Client{Transport: restartedCapture}),
		authhttp.WithoutLogging(),
	)
	restartedReplay, err := restartedClient.Fetch(ctx, restartedServer.URL+"/paid", &authhttp.SimplifiedFetchRequestOptions{
		Method: http.MethodGet, Headers: map[string]string{HeaderBSVPayment: payment},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = restartedReplay.Body.Close()
	if restartedReplay.StatusCode != http.StatusBadRequest && restartedReplay.StatusCode != http.StatusConflict {
		t.Fatalf("restart replay status = %d", restartedReplay.StatusCode)
	}
	if runs.Load() != 2 || internalized.Load() != 2 {
		t.Fatalf("restart replay served or internalized: handler=%d internalized=%d", runs.Load(), internalized.Load())
	}
	restartedTxReplay, err := restartedClient.Fetch(ctx, restartedServer.URL+"/paid", &authhttp.SimplifiedFetchRequestOptions{Method: http.MethodGet})
	if err != nil {
		t.Fatal(err)
	}
	_ = restartedTxReplay.Body.Close()
	if restartedTxReplay.StatusCode != http.StatusOK || runs.Load() != 3 || internalized.Load() != 3 {
		t.Fatalf("restart fresh-prefix payment: status=%d handler=%d internalized=%d", restartedTxReplay.StatusCode, runs.Load(), internalized.Load())
	}
	restartedReuse, err := restartedClient.Fetch(ctx, restartedServer.URL+"/paid", &authhttp.SimplifiedFetchRequestOptions{Method: http.MethodGet})
	if err != nil {
		t.Fatal(err)
	}
	restartedReuseBody, _ := io.ReadAll(restartedReuse.Body)
	_ = restartedReuse.Body.Close()
	restartedPayment, restartedErr := parseBRC105Payment(restartedCapture.payment())
	if restartedErr != nil || !bytes.Equal(originalPayment.Transaction, restartedPayment.Transaction) ||
		originalPayment.DerivationPrefix == restartedPayment.DerivationPrefix {
		t.Fatalf("restart reuse did not present the same transaction with a fresh prefix: %v", restartedErr)
	}
	if (restartedReuse.StatusCode != http.StatusBadRequest && restartedReuse.StatusCode != http.StatusConflict) ||
		!strings.Contains(string(restartedReuseBody), "ERR_PAYMENT_FAILED") || runs.Load() != 3 || internalized.Load() != 3 {
		t.Fatalf("restart same tx with fresh prefix: status=%d body=%q handler=%d internalized=%d",
			restartedReuse.StatusCode, restartedReuseBody, runs.Load(), internalized.Load())
	}
}

func assertTreeOmitsPublicKey(t *testing.T, root string, publicKey *ec.PublicKey) {
	t.Helper()
	compressed, uncompressed := publicKey.Compressed(), publicKey.Uncompressed()
	secrets := map[string][]byte{
		"compressed bytes": compressed, "uncompressed bytes": uncompressed,
		"compressed hex": []byte(hex.EncodeToString(compressed)), "uncompressed hex": []byte(hex.EncodeToString(uncompressed)),
		"compressed base64":   []byte(base64.StdEncoding.EncodeToString(compressed)),
		"uncompressed base64": []byte(base64.StdEncoding.EncodeToString(uncompressed)),
	}
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() {
			return walkErr
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for encoding, secret := range secrets {
			if bytes.Contains(raw, secret) {
				t.Errorf("payer identity persisted as %s in %s", encoding, filepath.Base(path))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func assertPaymentHasOneP2PKHOutput(t *testing.T, tx *transaction.Transaction) {
	t.Helper()
	if tx == nil || len(tx.Outputs) != 1 || tx.Outputs[0].LockingScript == nil || !tx.Outputs[0].LockingScript.IsP2PKH() {
		t.Fatalf("payment carries a marker, extra output, or non-P2PKH output: %+v", tx)
	}
}

func TestBRC105PaidRouteCORSPreflight(t *testing.T) {
	_, _, nodeWallet := newKeyWallet(t)
	srv := NewServer(withEarnings(t, ServerConfig{
		PaymentSatoshis: 10, PayeeScriptHex: testPayeeScript(t), Wallet: nodeWallet, DataDir: t.TempDir(),
	}))
	t.Cleanup(srv.Close)
	for _, route := range []struct{ method, path string }{
		{http.MethodGet, "/status"}, {http.MethodGet, "/stats"}, {http.MethodGet, "/headers/tip"},
		{http.MethodGet, "/headers/range"}, {http.MethodGet, "/tx/" + strings.Repeat("a", 64) + "/beef"},
		{http.MethodPost, "/data"}, {http.MethodGet, "/data/subscribe"}, {http.MethodGet, "/overlay/lookup"},
		{http.MethodGet, "/topics"}, {http.MethodGet, "/topics/example"}, {http.MethodGet, "/identity/example"},
		{http.MethodGet, "/mempool/watch"}, {http.MethodGet, "/mempool/watch/history"},
		{http.MethodGet, "/mempool/watch/subscribe"}, {http.MethodPost, "/broadcast"}, {http.MethodPost, "/relay/q"},
	} {
		req := httptest.NewRequest(http.MethodOptions, route.path, nil)
		req.Header.Set("Access-Control-Request-Method", route.method)
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusNoContent {
			t.Errorf("OPTIONS %s = %d", route.path, w.Code)
		}
		for _, header := range []string{headerBRC105Version, headerBRC105Sats, headerBRC105Prefix, headerBRC105Paid} {
			if !httpHeaderListContains(w.Header().Get("Access-Control-Expose-Headers"), header) {
				t.Errorf("OPTIONS %s does not expose %s", route.path, header)
			}
		}
		if !httpHeaderListContains(w.Header().Get("Access-Control-Allow-Headers"), HeaderBSVPayment) {
			t.Errorf("OPTIONS %s does not allow %s", route.path, HeaderBSVPayment)
		}
	}
}

func TestBRC105OptionalAuthPaysAnvilRouteEndToEnd(t *testing.T) {
	serverKey, serverIdentity, _ := newKeyWallet(t)
	nodeWallet := wallet.NewTestWallet(t, serverKey)
	nodeWallet.OnInternalizeAction().ReturnSuccess(&wallet.InternalizeActionResult{Accepted: true})
	srv := NewServer(withEarnings(t, ServerConfig{
		PaymentSatoshis: 5, PayeeScriptHex: testPayeeScript(t), Wallet: nodeWallet,
		IdentityPub: serverIdentity, DataDir: t.TempDir(),
	}))
	t.Cleanup(srv.Close)
	const paidPath = "/brc105-optional-auth-test"
	srv.mux.HandleFunc("GET "+paidPath, srv.openRead(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	clientWallet := wallet.NewTestWalletForRandomKey(t)
	brc105PayRequestedOutput(t, clientWallet)
	client := authhttp.New(clientWallet, authhttp.WithoutLogging())
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	resp, err := client.Fetch(ctx, ts.URL+paidPath, &authhttp.SimplifiedFetchRequestOptions{Method: http.MethodGet})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get(headerBRC105Paid) != "5" {
		t.Fatalf("priced optional-auth route = %d paid=%q", resp.StatusCode, resp.Header.Get(headerBRC105Paid))
	}
}

func httpHeaderListContains(list, name string) bool {
	for _, value := range strings.Split(list, ",") {
		if http.CanonicalHeaderKey(strings.TrimSpace(value)) == http.CanonicalHeaderKey(name) {
			return true
		}
	}
	return false
}
