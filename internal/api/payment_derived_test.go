package api

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	bsvscript "github.com/bsv-blockchain/go-sdk/script"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

func directPrivacyGate(t *testing.T, legacy bool) (*PaymentGate, *realBRC121Node) {
	t.Helper()
	node := newRealBRC121Node(t)
	pg := NewPaymentGate(PaymentGateConfig{
		PriceSats: 100, PayeeScriptHex: testPayeeScript(t), ARCClient: mockARCServer(t),
		Wallet: node.nw.Wallet(), PaymentScripts: node.nw.PaymentScripts(),
		LegacyFixedPayee: legacy, DataDir: t.TempDir(),
	})
	t.Cleanup(pg.close)
	return pg, node
}

func directOffer(t *testing.T, pg *PaymentGate) directPaymentOffer {
	t.Helper()
	w := serveGate(pg, http.MethodGet, "/paid", "", "")
	if w.Code != http.StatusPaymentRequired {
		t.Fatalf("offer status = %d: %s", w.Code, w.Body.String())
	}
	var offer directPaymentOffer
	if err := json.Unmarshal(w.Body.Bytes(), &offer); err != nil {
		t.Fatal(err)
	}
	return offer
}

func TestDirectChallengesUseDifferentDerivedScriptsAndRecordOneEarning(t *testing.T) {
	pg, node := directPrivacyGate(t, false)
	first := directOffer(t, pg)
	second := directOffer(t, pg)
	if first.PayeeLockingScriptHex == "" || first.PayeeLockingScriptHex == second.PayeeLockingScriptHex {
		t.Fatalf("challenge scripts = %q and %q", first.PayeeLockingScriptHex, second.PayeeLockingScriptHex)
	}
	if first.PayeeLockingScriptHex == testPayeeScript(t) {
		t.Fatal("direct challenge reused the identity script")
	}
	lock, err := bsvscript.NewFromHex(first.PayeeLockingScriptHex)
	if err != nil || !lock.IsP2PKH() {
		t.Fatalf("direct payment output carries a marker or non-P2PKH script: %q (%v)", first.PayeeLockingScriptHex, err)
	}

	payment := signedEFPaying(t, paidOut{script: first.PayeeLockingScriptHex, sats: 100})
	w := serveGate(pg, http.MethodGet, "/paid", HeaderBSVPayment, payment)
	if w.Code != http.StatusOK {
		t.Fatalf("payment status = %d: %s", w.Code, w.Body.String())
	}
	records, err := node.nw.PaymentScripts().ScanCandidates(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	foundPending := false
	for _, record := range records {
		if record.ScriptHex == first.PayeeLockingScriptHex && record.PendingTxID != "" {
			foundPending = true
		}
	}
	if !foundPending {
		t.Fatalf("accepted derived output is not pending for the scanner: %+v", records)
	}
	ordinary, err := node.nw.Wallet().ListOutputs(t.Context(), sdk.ListOutputsArgs{Basket: "default"}, "direct-privacy-test")
	if err != nil {
		t.Fatal(err)
	}
	if ordinary.TotalOutputs != 0 {
		t.Fatalf("default outputs = %d, want zero", ordinary.TotalOutputs)
	}
}

func TestLegacyFixedPayeeSettingControlsAcceptance(t *testing.T) {
	pg, _ := directPrivacyGate(t, false)
	legacyPayment := signedEFPaying(t, paidOut{script: testPayeeScript(t), sats: 100})
	refused := serveGate(pg, http.MethodGet, "/paid", HeaderBSVPayment, legacyPayment)
	if refused.Code == http.StatusOK {
		t.Fatal("legacy fixed-payee payment was accepted while disabled")
	}
	wrongPayee := serveGate(pg, http.MethodGet, "/paid", HeaderBSVPayment,
		signedEFPaying(t, paidOut{script: "76a914000000000000000000000000000000000000000088ac", sats: 100}))
	if refused.Code != wrongPayee.Code || refused.Body.String() != wrongPayee.Body.String() {
		t.Fatalf("disabled legacy answer differs from wrong payee: legacy=%d %s wrong=%d %s",
			refused.Code, refused.Body.String(), wrongPayee.Code, wrongPayee.Body.String())
	}

	legacyGate, node := directPrivacyGate(t, true)
	accepted := serveGate(legacyGate, http.MethodGet, "/paid", HeaderBSVPayment,
		signedEFPaying(t, paidOut{script: testPayeeScript(t), sats: 100}))
	if accepted.Code != http.StatusOK {
		t.Fatalf("legacy payment status = %d: %s", accepted.Code, accepted.Body.String())
	}
	records, err := node.nw.PaymentScripts().ScanCandidates(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	foundPending := false
	for _, record := range records {
		if record.ScriptHex == testPayeeScript(t) && record.PendingTxID != "" {
			foundPending = true
		}
	}
	if !foundPending {
		t.Fatalf("accepted legacy output is not pending for the scanner: %+v", records)
	}
}
