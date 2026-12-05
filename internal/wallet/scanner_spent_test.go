package wallet

import (
	"context"
	"testing"

	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

// An earnings output the operator already withdrew is still listed at its
// derived script by the address listing (the withdrawal not yet seen as
// spending it), and the script is still a scan candidate; the scanner must
// treat the spent outpoint as known and never insert it a second time.
func TestWithdrawnEarningStillListedIsNotInsertedAgain(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	ctx := context.Background()
	record, lock := liveDerivedPaymentScript(t, nw, "withdrawn-then-listed")
	payment := newScannerPaymentFixture(t, nw, lock, 10_000)
	txid := payment.tx.TxID().String()

	// What the gate does on acceptance (recordDirectEarning, payment_derived.go).
	if err := nw.paymentScripts.Claim(record, txid); err != nil {
		t.Fatal(err)
	}
	if err := nw.paymentScripts.MarkPending(record, txid, 0); err != nil {
		t.Fatal(err)
	}
	if err := InternalizeEarnings(ctx, nw.inner, payment.beef, 0, EarningsDerivation{
		Protocol: record.Protocol, KeyID: record.KeyID, Counterparty: record.Counterparty,
	}, "Direct payment", nil, "anvil-scanner"); err != nil {
		t.Fatal(err)
	}
	if err := nw.paymentScripts.Complete(record, txid, 0); err != nil {
		t.Fatal(err)
	}

	withdrawn, err := nw.Withdraw(ctx, WithdrawRequest{Address: withdrawTestAddress(t)})
	if err != nil {
		t.Fatal(err)
	}
	if withdrawn.Source != txid+".0" && withdrawn.Source != txid+":0" {
		t.Fatalf("withdrawal spent %q, want the inserted payment %s", withdrawn.Source, txid)
	}
	earnings, err := ListAllOutputs(ctx, nw.inner, sdk.ListOutputsArgs{Basket: EarningsBasket}, "anvil-scanner")
	if err != nil || len(earnings.Outputs) != 0 {
		t.Fatalf("earnings after the withdrawal = %+v error=%v, want empty", earnings, err)
	}

	// The address listing still shows the withdrawn output; its script is still a candidate.
	setScannerFixtures(t, nw.scanner, payment)
	result, err := nw.scanner.Scan(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if result.Internalized != 0 || result.AlreadyKnown != 1 || result.Errors != 0 {
		t.Fatalf("scan of a withdrawn earning = %+v, want it already known", result)
	}
	earnings, err = ListAllOutputs(ctx, nw.inner, sdk.ListOutputsArgs{Basket: EarningsBasket}, "anvil-scanner")
	if err != nil || len(earnings.Outputs) != 0 {
		t.Fatalf("a withdrawn earning was inserted again: %+v error=%v", earnings, err)
	}
	for _, basket := range []string{"default", BondBasket} {
		listed, err := ListAllOutputs(ctx, nw.inner, sdk.ListOutputsArgs{Basket: basket}, "anvil-scanner")
		if err != nil || len(listed.Outputs) != 0 {
			t.Fatalf("%s after the scan = %+v error=%v, want empty", basket, listed, err)
		}
	}
}
