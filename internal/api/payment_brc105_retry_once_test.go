package api

import (
	"errors"
	"net/http"
	"sync/atomic"
	"testing"

	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

// brc105ReserveCount is the recovery store's reserved-slot count.
func brc105ReserveCount(gate *PaymentGate) int {
	gate.brc105.recovery.mu.Lock()
	defer gate.brc105.recovery.mu.Unlock()
	return gate.brc105.recovery.count
}

// Ten retries of a payment whose insertion stays uncertain leave one record
// and one reserved slot: a retry reuses the record its first attempt kept,
// and leaves it released for the retry pass.
func TestBRC105RetriesOfAnUncertainPaymentKeepOneRecord(t *testing.T) {
	serverKey, _, _ := newKeyWallet(t)
	base := wallet.NewTestWallet(t, serverKey)
	node := &brc105ScriptedWallet{Interface: base, settle: func(int, wallet.InternalizeActionArgs) (*wallet.InternalizeActionResult, error) {
		return nil, errors.New("failed to internalize action: database is locked")
	}}
	var runs atomic.Int32
	gate, server := newBRC105Harness(t, node, t.TempDir(), &runs)
	defer gate.close()
	defer server.Close()
	clientWallet := wallet.NewTestWalletForRandomKey(t)
	brc105PayRequestedOutput(t, clientWallet)
	capture := &brc105CaptureTransport{base: http.DefaultTransport}
	client := authhttp.New(clientWallet, authhttp.WithHttpClient(&http.Client{Transport: capture}), authhttp.WithoutLogging())
	if resp := brc105Fetch(t, client, server.URL+"/paid", nil); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("first attempt status = %d, want 503 retry the same transaction", resp.StatusCode)
	}
	payment := capture.payment()
	if payment == "" {
		t.Fatal("client sent no payment")
	}
	if brc105PendingCount(t, gate) != 1 || brc105ReserveCount(gate) != 1 {
		t.Fatalf("after the first attempt records=%d reserved=%d, want 1,1", brc105PendingCount(t, gate), brc105ReserveCount(gate))
	}
	for attempt := 1; attempt <= 10; attempt++ {
		retry := brc105Fetch(t, client, server.URL+"/paid", map[string]string{HeaderBSVPayment: payment})
		if retry.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("retry %d status = %d, want 503", attempt, retry.StatusCode)
		}
	}
	if node.callCount() != 11 || runs.Load() != 0 {
		t.Fatalf("after ten retries wallet=%d handler=%d, want 11,0", node.callCount(), runs.Load())
	}
	if brc105PendingCount(t, gate) != 1 || brc105ReserveCount(gate) != 1 {
		t.Fatalf("after ten retries records=%d reserved=%d, want 1,1", brc105PendingCount(t, gate), brc105ReserveCount(gate))
	}
	if free := gate.brc105.recovery.retryable(); len(free) != 1 {
		t.Fatalf("records a retry pass may take = %d, want the one record, released", len(free))
	}
}
