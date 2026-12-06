package wallet

import (
	"testing"
	"time"

	"github.com/syndtr/goleveldb/leveldb"
)

func paymentScriptOnDisk(t *testing.T, store *PaymentScriptStore, record PaymentScript) bool {
	t.Helper()
	_, err := store.db.Get(paymentScriptKey(record), nil)
	if err == leveldb.ErrNotFound {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	return true
}

// A record past PaymentChallengeTTL plus PaymentScanGrace is deleted by the
// next scanner pass with no new challenge; one inside the grace is kept and
// still found.
func TestScannerPassDeletesExpiredPaymentScriptWithoutNewChallenge(t *testing.T) {
	store := newTestPaymentScriptStore(t)
	issuedAt := time.Now()
	expired := PaymentScript{Binding: "old-binding", ScriptHex: "51", KeyID: "old", Counterparty: "self",
		ExpiresAt: issuedAt.Add(PaymentChallengeTTL).Unix()}
	if err := store.Save(expired, issuedAt); err != nil {
		t.Fatal(err)
	}
	later := issuedAt.Add(PaymentChallengeTTL + time.Hour)
	inGrace := PaymentScript{Binding: "grace-binding", ScriptHex: "52", KeyID: "grace", Counterparty: "self",
		ExpiresAt: later.Unix()}
	if err := store.Save(inGrace, later); err != nil {
		t.Fatal(err)
	}
	// Save at "later" is inside the grace of the first, which stays.
	if !paymentScriptOnDisk(t, store, expired) {
		t.Fatal("setup: the first record should still be on disk")
	}
	now := issuedAt.Add(PaymentChallengeTTL + PaymentScanGrace + time.Minute)
	records, err := store.ScanCandidates(now)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || records[0].KeyID != "grace" {
		t.Fatalf("scan candidates = %+v", records)
	}
	if paymentScriptOnDisk(t, store, expired) {
		t.Fatal("expired payment script record still in the wallet database after a scanner pass")
	}
	if !paymentScriptOnDisk(t, store, inGrace) {
		t.Fatal("a record inside the scan grace was deleted")
	}
}

// The same deletion happens when the store opens at startup.
func TestStartupDeletesExpiredPaymentScript(t *testing.T) {
	db, err := leveldb.OpenFile(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := newPaymentScriptStore(db)
	old := time.Now().Add(-PaymentChallengeTTL - PaymentScanGrace - time.Hour)
	expired := PaymentScript{Binding: "old-binding", ScriptHex: "51", KeyID: "old", Counterparty: "self",
		ExpiresAt: old.Unix()}
	if err := store.Save(expired, old); err != nil {
		t.Fatal(err)
	}
	if !paymentScriptOnDisk(t, store, expired) {
		t.Fatal("setup: the expired record should be on disk before the restart")
	}
	restarted := newPaymentScriptStore(db)
	if paymentScriptOnDisk(t, restarted, expired) {
		t.Fatal("expired payment script record survived startup")
	}
}
