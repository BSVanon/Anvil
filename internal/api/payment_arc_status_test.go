package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/BSVanon/Anvil/internal/txrelay"
)

// mockARCWithStatus returns an ARC client whose server answers every submit
// with txStatus status at blockHeight height.
func mockARCWithStatus(t *testing.T, status string, height uint32) *txrelay.ARCClient {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(txrelay.ARCResponse{TxID: submittedTxID(t, r), Status: status, BlockHeight: height})
	}))
	t.Cleanup(srv.Close)
	return txrelay.NewARCClient(srv.URL, "")
}

// ambiguousARCStatuses are statuses that may still transition to network
// acceptance. They require a same-transaction retry, not another payment.
var ambiguousARCStatuses = []string{
	"", "UNKNOWN", "QUEUED", "RECEIVED", "STORED",
	"ANNOUNCED_TO_NETWORK", "REQUESTED_BY_NETWORK", "SENT_TO_NETWORK", "ACCEPTED_BY_NETWORK",
	"SEEN_IN_ORPHAN_MEMPOOL", "DOUBLE_SPEND_ATTEMPTED", "MINED_IN_STALE_BLOCK",
}

// A direct payment is accepted only when ARC reports SEEN_ON_NETWORK or MINED.
func TestDirectPaymentNeedsNetworkAcceptance(t *testing.T) {
	payee := testPayeeScript(t)
	payees := []Payee{{Role: "infrastructure", LockingScriptHex: payee, AmountSats: 100}}
	pay := func(status string) error {
		pg := NewPaymentGate(PaymentGateConfig{
			PriceSats: 100, PayeeScriptHex: payee,
			ARCClient: mockARCWithStatus(t, status, 0),
		})
		ef, err := buildSignedDirectPaymentTx(t, payee, 100).EFHex()
		if err != nil {
			t.Fatalf("serialize extended format: %v", err)
		}
		_, err = pg.verifyDirectPayment(context.Background(), ef, payees)
		return err
	}
	for _, status := range ambiguousARCStatuses {
		err := pay(status)
		var refusal *paymentRefusal
		if !errors.As(err, &refusal) || refusal.code != codePaymentSubmitUncertain || refusal.retryAfter == 0 {
			t.Fatalf("ARC status %q: want a retryable %s refusal, got %v", status, codePaymentSubmitUncertain, err)
		}
	}
	if err := pay("REJECTED"); err == nil {
		t.Fatal("ARC status REJECTED was accepted")
	} else {
		var refusal *paymentRefusal
		if !errors.As(err, &refusal) || refusal.code != codePaymentNotAccepted {
			t.Fatalf("ARC status REJECTED: want an outright refusal, got %v", err)
		}
	}
	if err := pay("SEEN_ON_NETWORK"); err != nil {
		t.Fatalf("ARC status SEEN_ON_NETWORK: want the payment accepted, got %v", err)
	}
}

// TestProofPaymentNeedsNetworkAcceptance predated the removed X402-Proof
// scheme and its require_mempool gate, which existed only for that scheme.
// TestDirectPaymentNeedsNetworkAcceptance above and
// TestMinedARCResponseNeedsLocalMerkleProof
// (payment_safety_regression_test.go) cover the same ARC-status and
// MINED/local-merkle-proof properties for the paths that survive.
