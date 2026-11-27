package api

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-sdk/chainhash"
)

func TestDirectPaymentCapacityTakenBeforeDecoding(t *testing.T) {
	previous := directPaymentSubmitSlots
	directPaymentSubmitSlots = make(chan struct{}, 1)
	directPaymentSubmitSlots <- struct{}{}
	t.Cleanup(func() { directPaymentSubmitSlots = previous })

	payee := testPayeeScript(t)
	pg := NewPaymentGate(PaymentGateConfig{
		PriceSats: 100, PayeeScriptHex: payee, ARCClient: txrelay.NewARCClient("http://127.0.0.1:1", ""),
	})
	_, err := pg.verifyDirectPayment(context.Background(), "not a transaction", []Payee{{
		Role: "infrastructure", LockingScriptHex: payee, AmountSats: 100,
	}})
	var refusal *paymentRefusal
	if !errors.As(err, &refusal) || refusal.code != codeDirectPaymentBusy {
		t.Fatalf("a request past the concurrency cap reached payment decoding: %v", err)
	}
}

func TestFullReplaySetAnswers503WithoutOffer(t *testing.T) {
	srv := testServerWithPaymentGate(t, 100)
	srv.paymentGate.arcClient = txrelay.NewARCClient("http://127.0.0.1:1", "")
	srv.paymentGate.replays = newPaymentReplaySet(time.Hour, 1, time.Now)
	old := replayTxID(1)
	srv.paymentGate.replays.begin(old)
	srv.paymentGate.replays.end(old, true)
	ef := signedEFPaying(t, paidOut{testPayeeScript(t), 100})
	w := serveDirectPayment(srv, "/stats", ef)
	var body codedError
	if w.Code != http.StatusServiceUnavailable || json.Unmarshal(w.Body.Bytes(), &body) != nil || body.Code != codePaymentReplayFull {
		t.Fatalf("full replay set: got %d %s, want 503 with %s", w.Code, w.Body.String(), codePaymentReplayFull)
	}
	if w.Header().Get(headerBRC121Sats) != "" {
		t.Fatal("full replay set advertised a BRC-121 payment")
	}
	if srv.paymentGate.replays.begin(old) {
		t.Fatal("full replay set evicted the accepted payment")
	}
}

func TestDisabledAppModelMakesNoPaymentOffer(t *testing.T) {
	srv := testServer(t)
	seedEnvelopeAt(t, srv.envelopeStore, "disabled", `{"paid":true}`, time.Now().Unix(), &envelope.Monetization{
		Model: envelope.MonetizationPassthrough, PayeeLockingScriptHex: appPayeeScript(), PriceSats: 50,
	})
	srv.paymentGate = NewPaymentGate(PaymentGateConfig{
		PriceSats: 100, PayeeScriptHex: testPayeeScript(t),
		Resolver: NewTopicMonetizationResolver(srv.envelopeStore), AllowPassthrough: false,
	})
	rebuildRoutes(srv)
	w := getWithHeaders(srv, "/data?topic=disabled", nil)
	if w.Code != http.StatusOK || w.Header().Get(headerBRC121Sats) != "" {
		t.Fatalf("disabled app model offered a payment that cannot unlock content: %d %s", w.Code, w.Body.String())
	}
}

// TestSplitPayeesNeedDistinctOutputs adapts the pre-removal test of the same
// name to the direct-payment path (X-Bsv-Payment): the old version proved
// this at the gate, through a challenge and a proof, both now gone; what it
// proved still needs proving through the one credential that survives it.
func TestSplitPayeesNeedDistinctOutputs(t *testing.T) {
	payee := testPayeeScript(t)
	srv := testServer(t)
	seedEnvelopeAt(t, srv.envelopeStore, "same-payee", `{"paid":true}`, time.Now().Unix(), &envelope.Monetization{
		Model: envelope.MonetizationSplit, PayeeLockingScriptHex: payee, PriceSats: 50,
	})
	srv.paymentGate = NewPaymentGate(PaymentGateConfig{
		PriceSats: 100, PayeeScriptHex: payee,
		Resolver: NewTopicMonetizationResolver(srv.envelopeStore), AllowSplit: true,
	})
	// A real, working ARC client: the payment must get past verification
	// far enough to reach matchPayees, not be refused earlier for having
	// none configured.
	srv.paymentGate.arcClient = usePaymentTransport(t, func(r *http.Request) (*http.Response, error) {
		return arcJSONResponse(t, r, "SEEN_ON_NETWORK"), nil
	})
	rebuildRoutes(srv)

	// The node (infrastructure, 100 sats) and the app (content, 50 sats)
	// deliberately share one payee script here. A single output large
	// enough for either requirement alone must not satisfy both: matchPayees
	// (payment_outputs.go) marks each output used at most once.
	ef := signedEFPaying(t, paidOut{payee, 100})
	w := serveDirectPayment(srv, "/data?topic=same-payee", ef)
	if w.Code != http.StatusPaymentRequired {
		t.Fatalf("one output satisfied two payee requirements: got %d %s", w.Code, w.Body.String())
	}
}

func TestARCResponseNamesSubmittedTransaction(t *testing.T) {
	submitted := chainhash.Hash(sha256.Sum256([]byte("submitted")))
	resp := &txrelay.ARCResponse{TxID: strings.Repeat("f", 64), Status: "SEEN_ON_NETWORK"}
	if err := checkARCAcceptance(resp, &submitted); err == nil {
		t.Fatal("accepted an ARC response naming a different transaction")
	}
}

func TestMinedARCResponseNeedsLocalMerkleProof(t *testing.T) {
	submitted := chainhash.Hash(sha256.Sum256([]byte("mined")))
	resp := &txrelay.ARCResponse{TxID: submitted.String(), Status: "MINED", BlockHeight: 800_000,
		BlockHash: "not-a-block-hash", MerklePath: "not-a-merkle-path"}
	pg := NewPaymentGate(PaymentGateConfig{
		PriceSats: 100, PayeeScriptHex: testPayeeScript(t),
		HeaderTip: func() uint32 { return 800_000 },
	})
	if err := checkARCAcceptance(resp, &submitted); err != nil {
		t.Fatalf("valid submitted txid was rejected before finality: %v", err)
	}
	if err := pg.checkPaymentFinality(resp, &submitted); err == nil {
		t.Fatal("accepted MINED without a proof against the node's headers")
	}
}
