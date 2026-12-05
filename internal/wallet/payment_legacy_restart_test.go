package wallet

import (
	"context"
	"encoding/hex"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

// The record the gate writes for a checked fixed-address payment before the
// network sees it (CheckedLegacyPayment; the stop and restart on the gate side
// are TestCheckedLegacyPaymentStopAfterAcceptanceKeepsItsRecord in
// internal/api) survives a restart, and the scan puts that coin in earnings
// although the bond is short; an identity coin with no record still goes to
// the bond.
func TestCheckedLegacyPaymentGoesToEarningsAfterRestart(t *testing.T) {
	nw, reopen, _ := newRestartableStorageBroadcastWallet(t)
	ctx := context.Background()
	identity, err := nw.inner.GetPublicKey(ctx, sdk.GetPublicKeyArgs{IdentityKey: true}, "legacy-restart")
	if err != nil {
		t.Fatal(err)
	}
	address, err := script.NewAddressFromPublicKey(identity.PublicKey, true)
	if err != nil {
		t.Fatal(err)
	}
	identityLock, err := p2pkh.Lock(address)
	if err != nil {
		t.Fatal(err)
	}
	payment := newScannerPaymentFixture(t, nw, identityLock, 800)
	txid := payment.tx.TxID().String()
	record := CheckedLegacyPayment(hex.EncodeToString(*identityLock), txid, 0, time.Now())
	if err := nw.paymentScripts.Save(record, time.Now()); err != nil {
		t.Fatal(err)
	}
	nw.Close() // the stop, after the network accepted the payment

	restarted := reopen()
	restarted.SetBondSats(5000)
	setScannerFixture(t, restarted.scanner, payment)
	if result, err := restarted.scanner.Scan(ctx); err != nil || result.Internalized != 1 || result.Errors != 0 {
		t.Fatalf("scan result=%+v error=%v", result, err)
	}
	includeCustom := true
	earnings, err := restarted.inner.ListOutputs(ctx, sdk.ListOutputsArgs{
		Basket: EarningsBasket, IncludeCustomInstructions: &includeCustom,
	}, "legacy-restart")
	if err != nil || earnings.TotalOutputs != 1 || len(earnings.Outputs) != 1 || earnings.Outputs[0].Satoshis != 800 {
		t.Fatalf("earnings=%+v error=%v, want the checked payment once", earnings, err)
	}
	got, err := DecryptEarningsDerivation(ctx, restarted.inner, earnings.Outputs[0].CustomInstructions, "legacy-restart")
	want := EarningsDerivation{Protocol: record.Protocol, KeyID: record.KeyID, Counterparty: "self"}
	if err != nil || got != want {
		t.Fatalf("signing data=%+v error=%v, want %+v", got, err, want)
	}
	for _, basket := range []string{BondBasket, "default"} {
		listed, err := restarted.inner.ListOutputs(ctx, sdk.ListOutputsArgs{Basket: basket}, "legacy-restart")
		if err != nil || listed.TotalOutputs != 0 {
			t.Fatalf("%s outputs=%+v error=%v, want none: the checked payment escaped earnings", basket, listed, err)
		}
	}
	candidates, err := restarted.paymentScripts.ScanCandidates(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, candidate := range candidates {
		if candidate.PendingTxID == txid {
			t.Fatalf("the inserted checked payment is still pending: %+v", candidate)
		}
	}

	unrecorded := newScannerPaymentFixture(t, restarted, identityLock, 900)
	setScannerFixture(t, restarted.scanner, unrecorded)
	if result, err := restarted.scanner.Scan(ctx); err != nil || result.Internalized != 1 || result.Errors != 0 {
		t.Fatalf("control scan result=%+v error=%v", result, err)
	}
	bond, err := restarted.inner.ListOutputs(ctx, sdk.ListOutputsArgs{Basket: BondBasket}, "legacy-restart")
	if err != nil || bond.TotalOutputs != 1 {
		t.Fatalf("bond outputs=%+v error=%v, want the unrecorded identity coin", bond, err)
	}
}
