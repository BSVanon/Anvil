package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func TestDirectPaymentAcceptedThroughWhatsOnChainAfterARCFailure(t *testing.T) {
	payee := testPayeeScript(t)
	tx := buildSignedDirectPaymentTx(t, payee, 100)
	arc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(arc.Close)
	woc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			TxHex string `json:"txhex"`
		}
		if json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&request) != nil {
			t.Error("could not decode WhatsOnChain request")
		}
		submitted, err := transaction.NewTransactionFromHex(request.TxHex)
		if err != nil {
			t.Errorf("standardized transaction did not parse: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(submitted.TxID().String())
	}))
	t.Cleanup(woc.Close)
	client := txrelay.NewARCClientFromBroadcasters([]txrelay.BroadcasterEndpoint{
		{Kind: txrelay.BroadcasterARC, URL: arc.URL},
		{Kind: txrelay.BroadcasterWhatsOnChain, URL: woc.URL},
	})
	gate := NewPaymentGate(PaymentGateConfig{PriceSats: 100, PayeeScriptHex: payee, ARCClient: client})
	ef, err := tx.EFHex()
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := gate.verifyDirectPayment(context.Background(), ef, []Payee{{Role: "infrastructure", LockingScriptHex: payee, AmountSats: 100}})
	if err != nil || receipt == nil || receipt.TxID != tx.TxID().String() {
		t.Fatalf("verifyDirectPayment = %+v, %v", receipt, err)
	}
}

func TestBRC121PaymentKeptWhenEveryBroadcasterFailsWithoutVerdict(t *testing.T) {
	fixture := newBRC121Fix(t, 100)
	arc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(arc.Close)
	woc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`"unexpected response code 500: Missing inputs"`))
	}))
	t.Cleanup(woc.Close)
	fixture.pg.arcClient = txrelay.NewARCClientFromBroadcasters([]txrelay.BroadcasterEndpoint{
		{Kind: txrelay.BroadcasterARC, URL: arc.URL},
		{Kind: txrelay.BroadcasterWhatsOnChain, URL: woc.URL},
	})
	fixture.pg.brc121.submit = nil

	w := fixture.serve(brc121Path, "10.0.0.1:1", fixture.payment(t, 100, brc121Pay{}))
	if w.Code != http.StatusServiceUnavailable || codeOf(t, w) != codeBRC121PaymentKept {
		t.Fatalf("want kept payment, got %d %s", w.Code, w.Body.String())
	}
	if internalizes, _ := fixture.wallet.recorded(); internalizes != 0 || fixture.journaled() != 1 {
		t.Fatalf("failed walk recorded=%d kept=%d, want 0/1", internalizes, fixture.journaled())
	}
}
