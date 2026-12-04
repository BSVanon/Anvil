package api

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-bsv-middleware/pkg/middleware"
	"github.com/bsv-blockchain/go-sdk/auth"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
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

	payer := newBRC121Payer()
	payee, _, _ := newKeyWallet(t)
	headers := payer.pay(t, payee.PubKey(), 10, time.Now(), brc121Pay{})
	atomicBEEF, err := base64.StdEncoding.DecodeString(headers[headerBRC121Beef])
	if err != nil {
		t.Fatal(err)
	}
	clientWallet := wallet.NewTestWalletForRandomKey(t)
	clientWallet.OnCreateAction().
		Expect(func(_ context.Context, args wallet.CreateActionArgs, originator string) {
			if originator != "auth-payment" || len(args.Outputs) != 1 || args.Outputs[0].Satoshis != 10 {
				t.Errorf("create action originator=%q outputs=%v", originator, args.Outputs)
			}
		}).
		ReturnSuccess(&wallet.CreateActionResult{Tx: atomicBEEF})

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
	if txReplay.StatusCode != http.StatusConflict || runs.Load() != 1 || internalized.Load() != 1 {
		t.Fatalf("same tx with a fresh prefix: status=%d handler=%d internalized=%d", txReplay.StatusCode, runs.Load(), internalized.Load())
	}

	server.Close()
	gate.brc121 = nil
	gate.close()
	restartedGate, restartedServer := newBRC105Harness(t, nodeWallet, dataDir, &runs)
	defer restartedGate.close()
	defer restartedServer.Close()
	restartedClient := authhttp.New(clientWallet, authhttp.WithoutLogging())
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
	if runs.Load() != 1 || internalized.Load() != 1 {
		t.Fatalf("restart replay served or internalized: handler=%d internalized=%d", runs.Load(), internalized.Load())
	}
	restartedTxReplay, err := restartedClient.Fetch(ctx, restartedServer.URL+"/paid", &authhttp.SimplifiedFetchRequestOptions{Method: http.MethodGet})
	if err != nil {
		t.Fatal(err)
	}
	_ = restartedTxReplay.Body.Close()
	if restartedTxReplay.StatusCode != http.StatusConflict || runs.Load() != 1 || internalized.Load() != 1 {
		t.Fatalf("restart tx replay with fresh prefix: status=%d handler=%d internalized=%d", restartedTxReplay.StatusCode, runs.Load(), internalized.Load())
	}
}

func TestBRC105PaidRouteCORSPreflight(t *testing.T) {
	_, _, nodeWallet := newKeyWallet(t)
	srv := NewServer(ServerConfig{
		PaymentSatoshis: 10, PayeeScriptHex: testPayeeScript(t), Wallet: nodeWallet, DataDir: t.TempDir(),
	})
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
	srv := NewServer(ServerConfig{
		PaymentSatoshis: 5, PayeeScriptHex: testPayeeScript(t), Wallet: nodeWallet,
		IdentityPub: serverIdentity, DataDir: t.TempDir(),
	})
	t.Cleanup(srv.Close)
	const paidPath = "/brc105-optional-auth-test"
	srv.mux.HandleFunc("GET "+paidPath, srv.openRead(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	payer := newBRC121Payer()
	payee, _, _ := newKeyWallet(t)
	headers := payer.pay(t, payee.PubKey(), 5, time.Now(), brc121Pay{})
	atomicBEEF, err := base64.StdEncoding.DecodeString(headers[headerBRC121Beef])
	if err != nil {
		t.Fatal(err)
	}
	clientWallet := wallet.NewTestWalletForRandomKey(t)
	clientWallet.OnCreateAction().ReturnSuccess(&wallet.CreateActionResult{Tx: atomicBEEF})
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
