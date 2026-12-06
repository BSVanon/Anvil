package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

// legacyCapGate is a gate on a fresh node wallet that takes checked
// fixed-address payments, with an ARC that counts the submits it sees.
func legacyCapGate(t *testing.T, answer func(http.ResponseWriter, string)) (*PaymentGate, *anvilwallet.NodeWallet, *atomic.Int32) {
	t.Helper()
	key, _ := ec.NewPrivateKey()
	nw := legacyRecordWallet(t, key.Wif(), t.TempDir())
	var submits atomic.Int32
	pg := NewPaymentGate(PaymentGateConfig{
		PriceSats: 100, PayeeScriptHex: testPayeeScript(t), ARCClient: legacyARC(t, func() { submits.Add(1) }, answer),
		Wallet: nw.Wallet(), PaymentScripts: nw.PaymentScripts(), LegacyFixedPayee: true, DataDir: t.TempDir(),
	})
	t.Cleanup(pg.close)
	return pg, nw, &submits
}

// With 1,000 checked legacy payments pending, the 1,001st is refused on the
// legacy path before the network sees it, with a 503 the client can retry,
// while a derived offer is still issued: the legacy cap is not the offer cap.
func TestLegacyPaymentCapRefusesLegacyPathWhileOffersSucceed(t *testing.T) {
	pg, nw, submits := legacyCapGate(t, arcStatus("SEEN_ON_NETWORK", 0))
	now := time.Now()
	for i := 0; i < 1_000; i++ {
		record := anvilwallet.CheckedLegacyPayment(testPayeeScript(t), fmt.Sprintf("%064x", i), 0, now)
		if err := nw.PaymentScripts().Save(record, now); err != nil {
			t.Fatalf("pending legacy record %d: %v", i, err)
		}
	}
	payment := signedEFPaying(t, paidOut{script: testPayeeScript(t), sats: 100})
	txid, _ := legacyPaymentOutpoint(t, payment)
	w := serveGate(pg, http.MethodGet, "/paid", HeaderBSVPayment, payment)
	var body codedError
	if err := json.NewDecoder(w.Body).Decode(&body); err != nil {
		t.Fatalf("legacy payment over the cap: status %d body %q", w.Code, w.Body.String())
	}
	if w.Code != http.StatusServiceUnavailable || body.Code != "ERR_PAYMENT_RECORDING" || w.Header().Get("Retry-After") == "" {
		t.Fatalf("legacy payment over the cap: status %d code %q retry-after %q, want 503 ERR_PAYMENT_RECORDING with Retry-After", w.Code, body.Code, w.Header().Get("Retry-After"))
	}
	if submits.Load() != 0 {
		t.Fatalf("ARC saw %d submits, want none: a payment the node cannot record is never sent", submits.Load())
	}
	if _, kept := legacyRecordFor(t, nw, txid); kept {
		t.Fatal("the refused legacy payment left a record")
	}
	offer := serveGate(pg, http.MethodGet, "/paid", "", "")
	if offer.Code != http.StatusPaymentRequired {
		t.Fatalf("derived offer with the legacy cap reached: status %d body %q, want 402", offer.Code, offer.Body.String())
	}
	var issued directPaymentOffer
	if err := json.NewDecoder(offer.Body).Decode(&issued); err != nil || issued.PayeeLockingScriptHex == "" || issued.PayeeLockingScriptHex == testPayeeScript(t) {
		t.Fatalf("derived offer = %+v (error %v), want a fresh issued script", issued, err)
	}
}

// A checked legacy payment whose outcome stayed uncertain and whose coin never
// appears is kept through the scan grace and is gone after it.
func TestUncertainLegacyPaymentIsGoneAfterGrace(t *testing.T) {
	pg, nw, submits := legacyCapGate(t, func(w http.ResponseWriter, _ string) { w.WriteHeader(http.StatusServiceUnavailable) })
	payment := signedEFPaying(t, paidOut{script: testPayeeScript(t), sats: 100})
	txid, vout := legacyPaymentOutpoint(t, payment)
	if w := serveGate(pg, http.MethodGet, "/paid", HeaderBSVPayment, payment); w.Code == http.StatusOK || submits.Load() != 1 {
		t.Fatalf("uncertain legacy payment: status %d submits %d", w.Code, submits.Load())
	}
	record, kept := legacyRecordFor(t, nw, txid)
	if !kept {
		t.Fatal("an uncertain legacy payment left no record")
	}
	assertCheckedLegacyRecord(t, record, testPayeeScript(t), txid, vout, false)

	afterGrace := time.Unix(record.ExpiresAt, 0).Add(anvilwallet.PaymentScanGrace + time.Minute)
	if candidates, err := nw.PaymentScripts().ScanCandidates(afterGrace); err != nil || len(candidates) != 0 {
		t.Fatalf("scan candidates after the grace = %+v (error %v), want none", candidates, err)
	}
	// Any save after the grace prunes it.
	later := anvilwallet.CheckedLegacyPayment(testPayeeScript(t), fmt.Sprintf("%064x", 7), 0, afterGrace)
	if err := nw.PaymentScripts().Save(later, afterGrace); err != nil {
		t.Fatal(err)
	}
	if stale, still := legacyRecordFor(t, nw, txid); still {
		t.Fatalf("an uncertain legacy payment whose coin never appeared outlived the grace: %+v", stale)
	}
}
