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
	node.directDir = t.TempDir()
	pg := NewPaymentGate(PaymentGateConfig{
		PriceSats: 100, PayeeScriptHex: testPayeeScript(t), ARCClient: mockARCServer(t),
		Wallet: node.nw.Wallet(), PaymentScripts: node.nw.PaymentScripts(),
		LegacyFixedPayee: legacy, DataDir: node.directDir,
	})
	t.Cleanup(pg.close)
	return pg, node
}

func directOffer(t *testing.T, pg *PaymentGate) directPaymentOffer {
	return directOfferAt(t, pg, "/paid")
}

func directOfferAt(t *testing.T, pg *PaymentGate, path string) directPaymentOffer {
	t.Helper()
	w := serveGate(pg, http.MethodGet, path, "", "")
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
	otherBinding := directOfferAt(t, pg, "/other")
	if first.PayeeLockingScriptHex == "" || first.PayeeLockingScriptHex == second.PayeeLockingScriptHex {
		t.Fatalf("challenge scripts = %q and %q", first.PayeeLockingScriptHex, second.PayeeLockingScriptHex)
	}
	if otherBinding.PayeeLockingScriptHex == first.PayeeLockingScriptHex ||
		otherBinding.PayeeLockingScriptHex == second.PayeeLockingScriptHex {
		t.Fatalf("different request binding reused a challenge script: %+v", otherBinding)
	}
	if first.PayeeLockingScriptHex == testPayeeScript(t) {
		t.Fatal("direct challenge reused the identity script")
	}
	lock, err := bsvscript.NewFromHex(first.PayeeLockingScriptHex)
	if err != nil || !lock.IsP2PKH() {
		t.Fatalf("direct payment output carries a marker or non-P2PKH script: %q (%v)", first.PayeeLockingScriptHex, err)
	}
	crossChallenge := serveGate(pg, http.MethodGet, "/paid", HeaderBSVPayment,
		signedEFPaying(t, paidOut{script: otherBinding.PayeeLockingScriptHex, sats: 100}))
	wrongScript := serveGate(pg, http.MethodGet, "/paid", HeaderBSVPayment,
		signedEFPaying(t, paidOut{script: "76a914000000000000000000000000000000000000000088ac", sats: 100}))
	if crossChallenge.Code == http.StatusOK || wrongScript.Code == http.StatusOK ||
		crossChallenge.Code != wrongScript.Code || crossChallenge.Body.String() != wrongScript.Body.String() {
		t.Fatalf("cross-challenge and wrong-script payments must share the refusal: cross=%d %s wrong=%d %s",
			crossChallenge.Code, crossChallenge.Body.String(), wrongScript.Code, wrongScript.Body.String())
	}

	payment, payerKey := signedEFPayingWithKey(t, paidOut{script: first.PayeeLockingScriptHex, sats: 100})
	paidTxBytes, paidTx, err := decodeDirectPaymentHeader(payment)
	if err != nil || len(paidTxBytes) == 0 {
		t.Fatalf("decode direct payment: bytes=%d error=%v", len(paidTxBytes), err)
	}
	assertPaymentHasOneP2PKHOutput(t, paidTx)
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
	for _, root := range []string{node.directDir, node.paymentDir, node.walletDir} {
		assertTreeOmitsPublicKey(t, root, payerKey.PubKey())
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
