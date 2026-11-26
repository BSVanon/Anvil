package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	bsvscript "github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
)

// paddedSignedDirectPayment is an X-Bsv-Payment fixture: a genuinely signed
// P2PKH spend (embedded source output + real signature, same shape as
// buildSignedDirectPaymentTx, payment_direct_verify_test.go) paying 200 sats
// to payeeScriptHex, padded with pad bytes in an OP_FALSE OP_RETURN output
// for header-size-cap testing. verifyDirectPaymentInputs verifies every
// input's signature unconditionally, so this fixture needs a real one.
// Returned pre-serialized as extended-format hex (EFHex requires the
// embedded source output tx.Bytes() alone would drop).
func paddedSignedDirectPayment(t *testing.T, payeeScriptHex string, pad int) string {
	t.Helper()
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	addr, err := bsvscript.NewAddressFromPublicKey(key.PubKey(), true)
	if err != nil {
		t.Fatalf("derive address: %v", err)
	}
	lockScript, err := p2pkh.Lock(addr)
	if err != nil {
		t.Fatalf("build lock script: %v", err)
	}
	sourceTx := transaction.NewTransaction()
	sourceTx.AddOutput(&transaction.TransactionOutput{Satoshis: 1000, LockingScript: lockScript})
	sourceTxID := sourceTx.TxID()

	tx := transaction.NewTransaction()
	tx.AddInput(&transaction.TransactionInput{
		SourceTXID:        sourceTxID,
		SourceTxOutIndex:  0,
		SequenceNumber:    0xffffffff,
		SourceTransaction: sourceTx,
	})
	payee, err := bsvscript.NewFromHex(payeeScriptHex)
	if err != nil {
		t.Fatalf("payee script: %v", err)
	}
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 200, LockingScript: payee})
	data := &bsvscript.Script{bsvscript.OpFALSE, bsvscript.OpRETURN}
	_ = data.AppendPushData(make([]byte, pad))
	tx.AddOutput(&transaction.TransactionOutput{LockingScript: data})

	unlock, err := p2pkh.Unlock(key, nil)
	if err != nil {
		t.Fatalf("create unlock template: %v", err)
	}
	tx.Inputs[0].UnlockingScriptTemplate = unlock
	if err := tx.Sign(); err != nil {
		t.Fatalf("sign tx: %v", err)
	}
	efHex, err := tx.EFHex()
	if err != nil {
		t.Fatalf("serialize extended format: %v", err)
	}
	return efHex
}

// serveGateMeasured is serveGate that also reports the bytes allocated while
// the request was served.
func serveGateMeasured(pg *PaymentGate, header, value string) (*httptest.ResponseRecorder, uint64) {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	w := serveGate(pg, http.MethodGet, "/status", header, value)
	runtime.ReadMemStats(&after)
	return w, after.TotalAlloc - before.TotalAlloc
}

// A payment header over maxPaymentHeaderBytes is refused with 431 before it
// is decoded, even when its content would pay; one at the cap is decoded.
func TestPaymentHeaderSizeCap(t *testing.T) {
	pg := testGate(t, 100)
	pg.arcClient = mockARCServer(t) // direct payments need ARC
	payee := testPayeeScript(t)
	direct := func(pad int) string { return paddedSignedDirectPayment(t, payee, pad) }
	atCap := strings.Repeat("ab", maxPaymentHeaderBytes/2)
	cases := []struct {
		name, header, value string
		wantCode            int
	}{
		{"direct payment under the cap pays", HeaderBSVPayment, direct(120 << 10), http.StatusOK},
		{"direct payment over the cap", HeaderBSVPayment, direct(140 << 10), http.StatusRequestHeaderFieldsTooLarge},
		{"direct payment at the cap is decoded", HeaderBSVPayment, atCap, http.StatusPaymentRequired},
		{"direct payment one byte over the cap", HeaderBSVPayment, atCap + "a", http.StatusRequestHeaderFieldsTooLarge},
	}
	for _, tc := range cases {
		w, alloc := serveGateMeasured(pg, tc.header, tc.value)
		if w.Code != tc.wantCode {
			t.Fatalf("%s (%d bytes): got %d %s, want %d", tc.name, len(tc.value), w.Code, w.Body.String(), tc.wantCode)
		}
		if tc.wantCode == http.StatusRequestHeaderFieldsTooLarge && alloc > 64<<10 {
			t.Fatalf("%s: refusing a %d-byte header allocated %d bytes, want under 64 KiB (no decode)", tc.name, len(tc.value), alloc)
		}
		t.Logf("%s: %d-byte header, status %d, %d bytes allocated", tc.name, len(tc.value), w.Code, alloc)
	}
}

// Reachability on a node configured like the live ones: no node price and
// the default app payment models on (internal/config/config.go). An
// unauthenticated caller publishes a topic that declares a price, and its
// payment header then reaches the transaction parse.
func TestX402ReachableOnFreeNodeThroughPublishedTopic(t *testing.T) {
	srv := testServer(t)
	srv.paymentGate = NewPaymentGate(PaymentGateConfig{
		Resolver:         NewTopicMonetizationResolver(srv.envelopeStore),
		AllowPassthrough: true,
		AllowSplit:       true,
		MaxAppPriceSats:  10000,
		ARCClient:        mockARCServer(t), // direct payments need ARC
	})
	srv.mux = http.NewServeMux()
	srv.routes()
	send := func(method, target, header, value string, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, bytes.NewReader(body))
		req.Host = "localhost"
		if header != "" {
			req.Header.Set(header, value)
		}
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		return w
	}

	env := &envelope.Envelope{Type: "data", Topic: "probe:priced", Payload: `{"probe":true}`, Durable: true, Timestamp: time.Now().Unix(),
		Monetization: &envelope.Monetization{Model: envelope.MonetizationPassthrough, PayeeLockingScriptHex: appPayeeScript(), PriceSats: 1}}
	env.Sign(mustKey(t))
	body, err := env.Marshal()
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	if w := send(http.MethodPost, "/data", "", "", body); w.Code != http.StatusOK {
		t.Fatalf("unauthenticated POST /data: got %d %s", w.Code, w.Body.String())
	}

	const target = "/data?topic=probe:priced"
	if w := send(http.MethodGet, target, HeaderBSVPayment, "00", nil); w.Code != http.StatusPaymentRequired || !strings.Contains(w.Body.String(), "invalid transaction in payment header") {
		t.Fatalf("X-Bsv-Payment: got %d %s, want 402 from the transaction parse", w.Code, w.Body.String())
	}
}
