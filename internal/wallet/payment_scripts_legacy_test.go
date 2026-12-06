package wallet

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

func legacyTxID(i int) string { return fmt.Sprintf("%064x", i) }

// A checked fixed-address payment's record is pending from before the network
// is asked. One the network never conclusively accepted is pruned at its
// expiry plus the scan grace, like an unpaid issued script; one whose
// transaction was accepted is marked so and stays until the scanner completes
// it. Both are scan candidates through the grace.
func TestUnacceptedLegacyPaymentIsPrunedAfterGraceAcceptedStays(t *testing.T) {
	store := newTestPaymentScriptStore(t)
	now := time.Now()
	unaccepted := CheckedLegacyPayment("51", legacyTxID(1), 0, now)
	accepted := CheckedLegacyPayment("51", legacyTxID(2), 1, now)
	for _, record := range []PaymentScript{unaccepted, accepted} {
		if err := store.Save(record, now); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.MarkPending(accepted, accepted.PendingTxID, accepted.PendingVout); err != nil {
		t.Fatal(err)
	}
	if stored, ok := storedScript(t, store, accepted); !ok || !stored.Accepted {
		t.Fatalf("accepted legacy record = %+v (present %v), want it marked accepted", stored, ok)
	}
	if stored, ok := storedScript(t, store, unaccepted); !ok || stored.Accepted {
		t.Fatalf("checked legacy record = %+v (present %v), want it present and not accepted", stored, ok)
	}

	insideGrace := now.Add(PaymentScanGrace - time.Minute)
	if candidates, err := store.ScanCandidates(insideGrace); err != nil || len(candidates) != 2 {
		t.Fatalf("scan candidates inside the grace = %d (error %v), want both legacy records", len(candidates), err)
	}

	afterGrace := now.Add(PaymentScanGrace + time.Minute)
	candidates, err := store.ScanCandidates(afterGrace)
	if err != nil || len(candidates) != 1 || candidates[0].PendingTxID != accepted.PendingTxID {
		t.Fatalf("scan candidates after the grace = %+v (error %v), want only the accepted record", candidates, err)
	}
	// The next save prunes: the unaccepted record goes, the accepted one stays.
	if err := store.Save(CheckedLegacyPayment("51", legacyTxID(3), 0, afterGrace), afterGrace); err != nil {
		t.Fatal(err)
	}
	if stored, ok := storedScript(t, store, unaccepted); ok {
		t.Fatalf("a legacy record the network never accepted outlived the grace: %+v", stored)
	}
	if stored, ok := storedScript(t, store, accepted); !ok || stored.PendingTxID != accepted.PendingTxID || !stored.Accepted {
		t.Fatalf("accepted legacy record after the grace = %+v (present %v), want it kept", stored, ok)
	}
}

// Pending legacy records have a cap of their own: 1,000 of them refuse the
// 1,001st, and neither cap counts the other kind, so a full legacy store still
// lets issued scripts be offered and a full issued store still records a
// checked legacy payment.
func TestPendingLegacyPaymentsHaveTheirOwnCap(t *testing.T) {
	store := newTestPaymentScriptStore(t)
	if store.legacyLimit != maxPendingLegacyPayments || maxPendingLegacyPayments != 1_000 {
		t.Fatalf("legacy limit = %d (constant %d), want 1000", store.legacyLimit, maxPendingLegacyPayments)
	}
	store.limit = 2
	now := time.Now()
	for i := 0; i < maxPendingLegacyPayments; i++ {
		if err := store.Save(CheckedLegacyPayment("51", legacyTxID(i), 0, now), now); err != nil {
			t.Fatalf("legacy record %d: %v", i, err)
		}
	}
	over := CheckedLegacyPayment("51", legacyTxID(maxPendingLegacyPayments), 0, now)
	if err := store.Save(over, now); !errors.Is(err, ErrLegacyPaymentsFull) {
		t.Fatalf("legacy record 1001 error = %v, want ErrLegacyPaymentsFull", err)
	}
	if _, ok := storedScript(t, store, over); ok {
		t.Fatal("a refused legacy record was stored")
	}
	issue := func(keyID string) error {
		return store.Save(PaymentScript{
			Binding: "GET example.invalid /paid", ScriptHex: "52", KeyID: keyID, Counterparty: "self",
			ExpiresAt: now.Add(PaymentChallengeTTL).Unix(),
		}, now)
	}
	for _, keyID := range []string{"issued-0", "issued-1"} {
		if err := issue(keyID); err != nil {
			t.Fatalf("offer %s with the legacy store full: %v", keyID, err)
		}
	}
	if err := issue("issued-2"); !errors.Is(err, ErrPaymentScriptStoreFull) {
		t.Fatalf("third offer with an issued limit of 2 error = %v, want ErrPaymentScriptStoreFull", err)
	}
	// Completing one legacy record frees one slot of the legacy cap only.
	first := CheckedLegacyPayment("51", legacyTxID(0), 0, now)
	if err := store.Complete(first, first.PendingTxID, first.PendingVout); err != nil {
		t.Fatal(err)
	}
	if err := store.Save(over, now); err != nil {
		t.Fatalf("legacy record after one completed: %v", err)
	}
	if err := issue("issued-3"); !errors.Is(err, ErrPaymentScriptStoreFull) {
		t.Fatalf("offer after a legacy completion error = %v, want the issued store still full", err)
	}
}
