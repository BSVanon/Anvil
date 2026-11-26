package api

import (
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// testPayeeScript returns a P2PKH locking script for testing.
func testPayeeScript(t *testing.T) string {
	t.Helper()
	addr, _ := script.NewAddressFromString("1A1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa")
	ls, _ := script.NewFromHex("76a91462e907b15cbf27d5425399ebf6f0fb50ebb88f1888ac")
	if addr != nil {
		// use the real script
		_ = ls
	}
	return "76a91462e907b15cbf27d5425399ebf6f0fb50ebb88f1888ac"
}

// testGate creates a PaymentGate with a known payee script.
func testGate(t *testing.T, priceSats int) *PaymentGate {
	t.Helper()
	return NewPaymentGate(PaymentGateConfig{
		PriceSats:      priceSats,
		PayeeScriptHex: testPayeeScript(t),
	})
}

// testServerWithPaymentGate creates a Server with a spec-compliant payment gate.
func testServerWithPaymentGate(t *testing.T, priceSats int) *Server {
	t.Helper()
	srv := testServer(t)
	srv.paymentGate = testGate(t, priceSats)
	srv.mux = http.NewServeMux()
	srv.routes()
	return srv
}

// X402Challenge named the removed X402-Proof scheme's 402 body. It is kept
// as an alias to the surviving direct-payment offer (payment_required.go) so
// this file's payment-test helpers, written against the old name, still
// compile and exercise the surviving X-Bsv-Payment path unchanged. A caller
// that needs a field the old challenge had and the offer does not — the old
// nonce UTXO, or the request method/path/query/header-hash binding — was
// testing the removed scheme itself and has no equivalent here.
type X402Challenge = directPaymentOffer

// getChallenge makes a request and decodes its 402 offer. It also gives
// srv's payment gate a test ARC client, if it has none: a direct payment
// (what buildProof now returns) needs ARC to be accepted, where the removed
// X402-Proof scheme's basic case did not.
func getChallenge(t *testing.T, srv *Server, method, path string) *X402Challenge {
	t.Helper()
	ensureAcceptingARCClient(t, srv.paymentGate)
	req := httptest.NewRequest(method, path, nil)
	req.Host = "localhost"
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusPaymentRequired {
		t.Fatalf("expected 402, got %d: %s", w.Code, w.Body.String())
	}
	var ch X402Challenge
	json.NewDecoder(w.Body).Decode(&ch)
	return &ch
}

// ensureAcceptingARCClient gives pg a test ARC client that reports
// SEEN_ON_NETWORK for any submission, if it does not already have one.
func ensureAcceptingARCClient(t *testing.T, pg *PaymentGate) {
	t.Helper()
	if pg == nil || pg.arcClient != nil {
		return
	}
	pg.arcClient = mockARCServer(t)
}

// buildProof returns a signed X-Bsv-Payment transaction, as hex, paying
// payeeScriptHex at least payeeSats. challenge is unused: a direct payment
// carries no challenge binding. The name and signature are unchanged from
// when this helper built an X402-Proof — X402-Proof was removed in v3.7.0,
// so every one of this file's many callers now pays through the surviving
// X-Bsv-Payment path instead, via queryWithProof (private_payment_test.go).
func buildProof(t *testing.T, challenge *X402Challenge, payeeSats uint64, payeeScriptHex string) string {
	t.Helper()
	_ = challenge
	return signedEFPaying(t, paidOut{script: payeeScriptHex, sats: payeeSats})
}

// --- Tests ---

// TestDirectPaymentAcceptsValidPayment: a direct payment to the right payee,
// for at least the price, is accepted and receives a receipt. Replaces
// TestX402AcceptsValidProofWithPayeeBinding — X-Bsv-Payment has no challenge
// to bind to, but still only accepts a payment to its own payee.
func TestDirectPaymentAcceptsValidPayment(t *testing.T) {
	srv := testServerWithPaymentGate(t, 100)
	payeeScript := testPayeeScript(t)

	ch := getChallenge(t, srv, "GET", "/status")
	proofB64 := buildProof(t, ch, 200, payeeScript)

	req := httptest.NewRequest("GET", "/status", nil)
	req.Host = "localhost"
	req.Header.Set(HeaderBSVPayment, proofB64)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if w.Header().Get(HeaderX402Receipt) == "" {
		t.Fatal("expected X402-Receipt header")
	}
}

func TestDirectPaymentRejectsWrongPayee(t *testing.T) {
	srv := testServerWithPaymentGate(t, 100)

	ch := getChallenge(t, srv, "GET", "/status")

	// Build a payment that pays a DIFFERENT script (not the node's payee).
	wrongPayee := "76a914000000000000000000000000000000000000000088ac"
	proofB64 := buildProof(t, ch, 200, wrongPayee)

	req := httptest.NewRequest("GET", "/status", nil)
	req.Host = "localhost"
	req.Header.Set(HeaderBSVPayment, proofB64)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusPaymentRequired {
		t.Fatalf("expected 402 for wrong payee, got %d: %s", w.Code, w.Body.String())
	}
}

func TestDirectPaymentRejectsInsufficientPayment(t *testing.T) {
	srv := testServerWithPaymentGate(t, 1000)
	payeeScript := testPayeeScript(t)

	ch := getChallenge(t, srv, "GET", "/status")
	proofB64 := buildProof(t, ch, 50, payeeScript) // pays 50, needs 1000

	req := httptest.NewRequest("GET", "/status", nil)
	req.Host = "localhost"
	req.Header.Set(HeaderBSVPayment, proofB64)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusPaymentRequired {
		t.Fatalf("expected 402 for insufficient payment, got %d: %s", w.Code, w.Body.String())
	}
}

func TestDirectPaymentRejectsReplayedPayment(t *testing.T) {
	srv := testServerWithPaymentGate(t, 100)
	payeeScript := testPayeeScript(t)

	ch := getChallenge(t, srv, "GET", "/status")
	proofB64 := buildProof(t, ch, 200, payeeScript)

	// First use succeeds.
	req1 := httptest.NewRequest("GET", "/status", nil)
	req1.Host = "localhost"
	req1.Header.Set(HeaderBSVPayment, proofB64)
	w1 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w1, req1)
	if w1.Code != http.StatusOK {
		t.Fatalf("first use: expected 200, got %d", w1.Code)
	}

	// Second use (replay) must fail — the transaction already paid.
	req2 := httptest.NewRequest("GET", "/status", nil)
	req2.Host = "localhost"
	req2.Header.Set(HeaderBSVPayment, proofB64)
	w2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w2, req2)
	if w2.Code != http.StatusPaymentRequired {
		t.Fatalf("replay: expected 402, got %d: %s", w2.Code, w2.Body.String())
	}
}

func TestX402FreeWhenZeroPrice(t *testing.T) {
	srv := testServer(t) // default: no payment gate

	req := httptest.NewRequest("GET", "/status", nil)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 when price=0, got %d", w.Code)
	}
}

func TestX402DiscoveryEndpoint(t *testing.T) {
	srv := testServerWithPaymentGate(t, 50)

	req := httptest.NewRequest("GET", "/.well-known/x402", nil)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}

	var body map[string]interface{}
	json.NewDecoder(w.Body).Decode(&body)
	if body["settlement"] != "BSV" {
		t.Fatalf("expected settlement=BSV, got %v", body["settlement"])
	}
	endpoints := body["endpoints"].([]interface{})
	if len(endpoints) == 0 {
		t.Fatal("expected gated endpoints")
	}
	first := endpoints[0].(map[string]interface{})
	if first["price"].(float64) != 50 {
		t.Fatalf("expected price=50, got %v", first["price"])
	}
}

func TestX402DiscoveryShowsZeroWhenFree(t *testing.T) {
	srv := testServer(t) // no payment gate

	req := httptest.NewRequest("GET", "/.well-known/x402", nil)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for x402 discovery even when free, got %d", w.Code)
	}
	// All prices should be 0
	var result map[string]interface{}
	json.NewDecoder(w.Body).Decode(&result)
	endpoints := result["endpoints"].([]interface{})
	for _, ep := range endpoints {
		em := ep.(map[string]interface{})
		if price, ok := em["price"].(float64); ok && price > 0 {
			t.Fatalf("expected price=0 for free node, got %v on %s", price, em["path"])
		}
	}
}

func TestProxyTrustFalseIgnoresXFF(t *testing.T) {
	rl := NewRateLimiter(2, false)
	handler := rl.Middleware(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	for i := 0; i < 10; i++ {
		req := httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = "1.2.3.4:12345"
		req.Header.Set("X-Forwarded-For", "10.0.0.1")
		w := httptest.NewRecorder()
		handler(w, req)
	}
	req := httptest.NewRequest("GET", "/", nil)
	req.RemoteAddr = "1.2.3.4:12345"
	req.Header.Set("X-Forwarded-For", "10.0.0.99")
	w := httptest.NewRecorder()
	handler(w, req)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 (XFF ignored), got %d", w.Code)
	}
}

func TestProxyTrustTrueUsesXFF(t *testing.T) {
	rl := NewRateLimiter(2, true)
	handler := rl.Middleware(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	for i := 0; i < 10; i++ {
		req := httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = "1.2.3.4:12345"
		req.Header.Set("X-Forwarded-For", "10.0.0.1")
		w := httptest.NewRecorder()
		handler(w, req)
	}
	req := httptest.NewRequest("GET", "/", nil)
	req.RemoteAddr = "1.2.3.4:12345"
	req.Header.Set("X-Forwarded-For", "10.0.0.99")
	w := httptest.NewRecorder()
	handler(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for different XFF IP, got %d", w.Code)
	}
}

func TestPaymentGateNilIsNoOp(t *testing.T) {
	var pg *PaymentGate // nil
	called := false
	handler := pg.Middleware(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	})
	req := httptest.NewRequest("GET", "/", nil)
	w := httptest.NewRecorder()
	handler(w, req)
	if !called {
		t.Fatal("nil gate should pass through")
	}
}

func TestNewPaymentGateRefusesWithoutPayee(t *testing.T) {
	pg := NewPaymentGate(PaymentGateConfig{
		PriceSats: 100,
		// PayeeScriptHex intentionally empty
	})
	if pg != nil {
		t.Fatal("expected nil gate when no payee script configured")
	}
}

func TestPaymentGateDisabledWithoutWalletInConfig(t *testing.T) {
	// Simulate: payment_satoshis > 0 but no payee script (what main.go does
	// without an identity WIF or wallet).
	pg := NewPaymentGate(PaymentGateConfig{
		PriceSats: 100,
		// PayeeScriptHex intentionally empty
	})
	if pg != nil {
		t.Fatal("gate should be nil when no payee script is set")
	}

	// Nil gate should pass through as no-op
	called := false
	handler := pg.Middleware(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	})
	req := httptest.NewRequest("GET", "/", nil)
	w := httptest.NewRecorder()
	handler(w, req)
	if !called {
		t.Fatal("disabled gate should pass through")
	}
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	t.Log("payment gate correctly disabled without wallet — free access")
}

func TestDirectPaymentRejectsEmptyHeader(t *testing.T) {
	payeeScript := testPayeeScript(t)
	pg := NewPaymentGate(PaymentGateConfig{
		PriceSats:      100,
		PayeeScriptHex: payeeScript,
		ARCClient:      mockARCServer(t), // direct payments need ARC
	})

	_, err := pg.verifyDirectPayment(t.Context(), "", []Payee{{Role: "infrastructure", LockingScriptHex: payeeScript, AmountSats: 100}})
	if err == nil {
		t.Fatal("should reject empty payment header")
	}
	if err.Error() != "empty payment header" {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestDirectPaymentRejectsGarbage(t *testing.T) {
	payeeScript := testPayeeScript(t)
	pg := NewPaymentGate(PaymentGateConfig{
		PriceSats:      100,
		PayeeScriptHex: payeeScript,
		ARCClient:      mockARCServer(t), // direct payments need ARC
	})

	_, err := pg.verifyDirectPayment(t.Context(), "not-a-transaction", []Payee{{Role: "infrastructure", LockingScriptHex: payeeScript, AmountSats: 100}})
	if err == nil {
		t.Fatal("should reject invalid transaction data")
	}
}

func TestDirectPaymentRejectsInsufficientOutputs(t *testing.T) {
	payeeScript := testPayeeScript(t)
	pg := NewPaymentGate(PaymentGateConfig{
		PriceSats:      100,
		PayeeScriptHex: payeeScript,
		ARCClient:      mockARCServer(t), // direct payments need ARC
	})

	// Build a raw tx paying a WRONG script
	wrongScript, _ := hex.DecodeString("76a914000000000000000000000000000000000000000088ac")
	txHex := hex.EncodeToString(buildRawTx(wrongScript, 200))
	_, err := pg.verifyDirectPayment(t.Context(), txHex, []Payee{{Role: "infrastructure", LockingScriptHex: payeeScript, AmountSats: 100}})
	if err == nil {
		t.Fatal("should reject tx that doesn't pay the declared payee")
	}
	t.Logf("correctly rejected: %v", err)
}

// buildRawTx constructs a minimal valid serialized BSV transaction using go-sdk.
func buildRawTx(lockingScript []byte, satoshis uint64) []byte {
	prevTxID, _ := chainhash.NewHashFromHex("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	tx := transaction.NewTransaction()
	tx.AddInput(&transaction.TransactionInput{
		SourceTXID:       prevTxID,
		SourceTxOutIndex: 0,
		SequenceNumber:   0xffffffff,
	})
	ls := make(script.Script, len(lockingScript))
	copy(ls, lockingScript)
	tx.AddOutput(&transaction.TransactionOutput{
		Satoshis:      satoshis,
		LockingScript: &ls,
	})
	return tx.Bytes()
}
