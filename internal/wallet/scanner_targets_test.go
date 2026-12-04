package wallet

import (
	"fmt"
	"testing"
	"time"

	"github.com/syndtr/goleveldb/leveldb"
)

func TestScanTargetRoutesOnlyIssuedPaymentsToEarnings(t *testing.T) {
	pendingRecord := PaymentScript{Binding: "binding", ScriptHex: "51", KeyID: "key"}
	pending := map[string]PaymentScript{"payment:2": pendingRecord}
	held := uint64(99)
	tests := []struct {
		name   string
		target scanTarget
		utxo   wocUTXO
		want   string
	}{
		{name: "derived issued script", target: scanTarget{payment: &pendingRecord}, want: EarningsBasket},
		{name: "accepted legacy outpoint", target: scanTarget{identity: true, pending: pending}, utxo: wocUTXO{TxHash: "payment", TxPos: 2}, want: EarningsBasket},
		{name: "identity fills bond", target: scanTarget{identity: true, bondHeld: &held, bondSats: 100}, utxo: wocUTXO{Value: 1}, want: BondBasket},
		{name: "identity does not overshoot bond", target: scanTarget{identity: true, bondHeld: &held, bondSats: 100}, utxo: wocUTXO{Value: 2}, want: "default"},
		{name: "identity excess is ordinary", target: scanTarget{identity: true, bondHeld: &held, bondSats: 99}, want: "default"},
		{name: "unissued address is ordinary", target: scanTarget{}, want: "default"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, got := test.target.destination(test.utxo)
			if got != test.want {
				t.Fatalf("destination=%q, want %q", got, test.want)
			}
		})
	}
}

func TestPaymentScannerRetainsAcceptedOutpointPastGrace(t *testing.T) {
	db, err := leveldb.OpenFile(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := newPaymentScriptStore(db)
	now := time.Now()
	pending := PaymentScript{Binding: "pending", ScriptHex: "51", KeyID: "pending-key", ExpiresAt: now.Add(-2 * PaymentScanGrace).Unix()}
	if err := store.Save(pending, now); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkPending(pending, fmt.Sprintf("%064x", 1), 0); err != nil {
		t.Fatal(err)
	}
	expired := PaymentScript{Binding: "expired", ScriptHex: "52", KeyID: "expired-key", ExpiresAt: now.Add(-2 * PaymentScanGrace).Unix()}
	if err := store.Save(expired, now); err != nil {
		t.Fatal(err)
	}

	records, err := store.ScanCandidates(now)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || records[0].Binding != pending.Binding || records[0].PendingTxID == "" {
		t.Fatalf("scan candidates=%+v, want only durable accepted outpoint", records)
	}
}
