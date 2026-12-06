package api

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/txrelay"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

// legacyStatusGate is a fixed-payee gate whose ARC answers every submit with
// the HTTP status and every status probe (a GET after a 462) with 404, so
// the probe finds nothing. submits counts the submits alone.
func legacyStatusGate(t *testing.T, status int) (*PaymentGate, *anvilwallet.NodeWallet, *atomic.Int32) {
	t.Helper()
	var submits atomic.Int32
	arc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		submits.Add(1)
		w.WriteHeader(status)
	}))
	t.Cleanup(arc.Close)
	key, _ := ec.NewPrivateKey()
	nw := legacyRecordWallet(t, key.Wif(), t.TempDir())
	pg := NewPaymentGate(PaymentGateConfig{
		PriceSats: 100, PayeeScriptHex: testPayeeScript(t), ARCClient: txrelay.NewARCClient(arc.URL, ""),
		Wallet: nw.Wallet(), PaymentScripts: nw.PaymentScripts(), LegacyFixedPayee: true, DataDir: t.TempDir(),
	})
	t.Cleanup(pg.close)
	return pg, nw, &submits
}

// Only ARC's conclusive refusal codes make a direct payment's refusal
// conclusive: a form or request error (460, 475) says nothing about the
// transaction bytes, so the record of a checked payment must stay.
func TestPaymentConclusivelyRefusedUsesARCRefusalCodes(t *testing.T) {
	for _, code := range []int{460, 461, 462, 463, 464, 465, 466, 468, 469, 471, 472, 473, 474, 475} {
		arcErr := &txrelay.ARCHTTPError{StatusCode: code, Body: "ARC answer"}
		want := arcErr.Refused()
		if got := paymentConclusivelyRefused(arcErr); got != want {
			t.Fatalf("ARC HTTP %d: conclusive=%v, want Refused()=%v", code, got, want)
		}
		if got := paymentConclusivelyRefused(errors.Join(errors.New("wrapped"), arcErr)); got != want {
			t.Fatalf("wrapped ARC HTTP %d: conclusive=%v, want %v", code, got, want)
		}
	}
	if paymentConclusivelyRefused(errors.New("transport failed")) {
		t.Fatal("a plain error is conclusive")
	}
	if !paymentConclusivelyRefused(paymentNotAccepted("REJECTED")) {
		t.Fatal("ARC's REJECTED verdict is not conclusive")
	}
}

// On the legacy path, an ARC request error keeps the checked payment's
// record for the scanner, and a conclusive refusal removes it.
func TestLegacyPaymentRecordSurvivesARCRequestError(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		kept   bool
	}{
		{name: "460 request error keeps the record", status: 460, kept: true},
		{name: "475 request error keeps the record", status: 475, kept: true},
		{name: "462 refusal removes the record", status: 462, kept: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pg, nw, submits := legacyStatusGate(t, tc.status)
			payment := signedEFPaying(t, paidOut{script: testPayeeScript(t), sats: 100})
			txid, _ := legacyPaymentOutpoint(t, payment)
			if w := serveGate(pg, http.MethodGet, "/paid", HeaderBSVPayment, payment); w.Code == http.StatusOK || submits.Load() != 1 {
				t.Fatalf("legacy payment answered ARC %d: status %d submits %d", tc.status, w.Code, submits.Load())
			}
			if _, kept := legacyRecordFor(t, nw, txid); kept != tc.kept {
				t.Fatalf("record kept after ARC %d = %v, want %v", tc.status, kept, tc.kept)
			}
		})
	}
}
