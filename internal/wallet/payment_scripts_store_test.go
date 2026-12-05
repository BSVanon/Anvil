package wallet

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/syndtr/goleveldb/leveldb"
)

func newTestPaymentScriptStore(t *testing.T) *PaymentScriptStore {
	t.Helper()
	db, err := leveldb.OpenFile(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return newPaymentScriptStore(db)
}

func storedScript(t *testing.T, store *PaymentScriptStore, record PaymentScript) (PaymentScript, bool) {
	t.Helper()
	records, err := store.list(func(candidate PaymentScript) bool { return candidate.KeyID == record.KeyID })
	if err != nil {
		t.Fatal(err)
	}
	if len(records) == 0 {
		return PaymentScript{}, false
	}
	return records[0], true
}

// A script whose payment was admitted and inserted stays, consumed, with its
// signing data through expiry plus grace, and is pruned after that.
func TestConsumedScriptStaysUntilExpiryPlusGraceThenIsPruned(t *testing.T) {
	store := newTestPaymentScriptStore(t)
	now := time.Now()
	record := PaymentScript{Binding: "b", ScriptHex: "51", KeyID: "consumed", Counterparty: "self", ExpiresAt: now.Unix()}
	if err := store.Save(record, now); err != nil {
		t.Fatal(err)
	}
	txid := fmt.Sprintf("%064x", 7)
	if err := store.Claim(record, txid); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkPending(record, txid, 0); err != nil {
		t.Fatal(err)
	}
	if err := store.Complete(record, txid, 1); err != nil {
		t.Fatal(err)
	}
	if stored, ok := storedScript(t, store, record); !ok || stored.PendingTxID != txid {
		t.Fatalf("completing another outpoint of the script cleared its pending marker: %+v", stored)
	}
	if err := store.Complete(record, txid, 0); err != nil {
		t.Fatal(err)
	}
	stored, ok := storedScript(t, store, record)
	if !ok || stored.PendingTxID != "" || stored.ConsumedTxID != txid || stored.KeyID != record.KeyID {
		t.Fatalf("completed record = %+v (present %v), want it kept, consumed, not pending", stored, ok)
	}

	insideGrace := now.Add(PaymentScanGrace - time.Minute)
	if err := store.Save(PaymentScript{Binding: "b", ScriptHex: "52", KeyID: "later-1", ExpiresAt: insideGrace.Unix()}, insideGrace); err != nil {
		t.Fatal(err)
	}
	candidates, err := store.ScanCandidates(insideGrace)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, candidate := range candidates {
		found = found || candidate.KeyID == record.KeyID
	}
	if !found {
		t.Fatalf("consumed script left the scanner before expiry plus grace: %+v", candidates)
	}

	afterGrace := now.Add(PaymentScanGrace + time.Minute)
	if err := store.Save(PaymentScript{Binding: "b", ScriptHex: "53", KeyID: "later-2", ExpiresAt: afterGrace.Unix()}, afterGrace); err != nil {
		t.Fatal(err)
	}
	if stored, ok := storedScript(t, store, record); ok {
		t.Fatalf("consumed script outlived expiry plus grace: %+v", stored)
	}
}

// A claimed script refuses every other transaction, also once its payment is
// complete, and accepts the claiming transaction again for a retry.
func TestClaimAdmitsOneTransaction(t *testing.T) {
	store := newTestPaymentScriptStore(t)
	now := time.Now()
	record := PaymentScript{Binding: "b", ScriptHex: "51", KeyID: "claimed", ExpiresAt: now.Add(PaymentChallengeTTL).Unix()}
	if err := store.Save(record, now); err != nil {
		t.Fatal(err)
	}
	first, second := fmt.Sprintf("%064x", 1), fmt.Sprintf("%064x", 2)
	if err := store.Claim(record, first); err != nil {
		t.Fatal(err)
	}
	if err := store.Claim(record, first); err != nil {
		t.Fatalf("the claiming transaction could not claim again for a retry: %v", err)
	}
	if err := store.Claim(record, second); !errors.Is(err, ErrPaymentScriptUsed) {
		t.Fatalf("second transaction claim error = %v, want ErrPaymentScriptUsed", err)
	}
	if err := store.MarkPending(record, first, 0); err != nil {
		t.Fatal(err)
	}
	if err := store.Complete(record, first, 0); err != nil {
		t.Fatal(err)
	}
	if err := store.Claim(record, second); !errors.Is(err, ErrPaymentScriptUsed) {
		t.Fatalf("second transaction claim after completion error = %v, want ErrPaymentScriptUsed", err)
	}
	if err := store.Claim(PaymentScript{Binding: "b", ScriptHex: "51", KeyID: "never-issued"}, first); err == nil {
		t.Fatal("a script the store never recorded was claimed")
	}
}
