package wallet

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

// Issued scripts stop being payable when they expire, leave the store after
// the scan grace, and the store holds at most its limit: at the limit a new
// offer is refused until expired records are pruned. A pending record is never
// pruned and keeps counting against the limit.
func TestIssuedScriptsExpireAndAreCapped(t *testing.T) {
	store := newTestPaymentScriptStore(t)
	if store.limit != maxPaymentScripts {
		t.Fatalf("store limit = %d, want %d", store.limit, maxPaymentScripts)
	}
	store.limit = 3
	now := time.Now()
	issue := func(keyID string, at time.Time) (PaymentScript, error) {
		record := PaymentScript{
			Binding: "GET example.invalid /paid", ScriptHex: "51", KeyID: keyID, Counterparty: "self",
			ExpiresAt: at.Add(PaymentChallengeTTL).Unix(),
		}
		return record, store.Save(record, at)
	}
	var issued []PaymentScript
	for i := 0; i < 3; i++ {
		record, err := issue(fmt.Sprintf("issued-%d", i), now)
		if err != nil {
			t.Fatal(err)
		}
		issued = append(issued, record)
	}
	if _, err := issue("over-the-limit", now); !errors.Is(err, ErrPaymentScriptStoreFull) {
		t.Fatalf("fourth offer error = %v, want ErrPaymentScriptStoreFull", err)
	}
	if _, ok := storedScript(t, store, PaymentScript{KeyID: "over-the-limit"}); ok {
		t.Fatal("a refused offer was stored")
	}
	txid := fmt.Sprintf("%064x", 9)
	if err := store.Claim(issued[0], txid); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkPending(issued[0], txid, 0); err != nil {
		t.Fatal(err)
	}

	// Expired: no longer payable, still scanned through the grace.
	expired := now.Add(PaymentChallengeTTL + time.Minute)
	if active, err := store.ActiveForBinding(issued[1].Binding, expired); err != nil || len(active) != 0 {
		t.Fatalf("active after expiry = %+v (error %v), want none", active, err)
	}
	if candidates, err := store.ScanCandidates(expired); err != nil || len(candidates) != 3 {
		t.Fatalf("scan candidates inside the grace = %d (error %v), want 3", len(candidates), err)
	}
	if _, err := issue("inside-grace", expired); !errors.Is(err, ErrPaymentScriptStoreFull) {
		t.Fatalf("offer inside the grace error = %v, want the store still full", err)
	}

	// After expiry plus grace: the two unpaid records are pruned by the next
	// offer, the pending one stays and still counts.
	afterGrace := now.Add(PaymentChallengeTTL + PaymentScanGrace + time.Minute)
	if _, err := issue("after-grace-1", afterGrace); err != nil {
		t.Fatalf("offer after the grace: %v", err)
	}
	for _, record := range issued[1:] {
		if stored, ok := storedScript(t, store, record); ok {
			t.Fatalf("expired unpaid record outlived the grace: %+v", stored)
		}
	}
	if stored, ok := storedScript(t, store, issued[0]); !ok || stored.PendingTxID != txid {
		t.Fatalf("pending record = %+v (present %v), want it kept", stored, ok)
	}
	if _, err := issue("after-grace-2", afterGrace); err != nil {
		t.Fatalf("second offer after the grace: %v", err)
	}
	if _, err := issue("after-grace-3", afterGrace); !errors.Is(err, ErrPaymentScriptStoreFull) {
		t.Fatalf("offer with the pending record and two live ones error = %v, want ErrPaymentScriptStoreFull", err)
	}
}
