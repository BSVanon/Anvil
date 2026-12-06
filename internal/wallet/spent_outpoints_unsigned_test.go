package wallet

import (
	"context"
	"fmt"
	"github.com/BSVanon/Anvil/internal/nodeaction"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

// insertedEarning puts one scanner-found payment into earnings the way the
// gate does, and returns the fixture and the payment's txid.
func insertedEarning(t *testing.T, nw *NodeWallet, keyID string) (scannerPaymentFixture, string) {
	t.Helper()
	ctx := context.Background()
	record, lock := liveDerivedPaymentScript(t, nw, keyID)
	payment := newScannerPaymentFixture(t, nw, lock, 10_000)
	txid := payment.tx.TxID().String()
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
	return payment, txid
}

// unsignedWithdrawal creates the action Withdraw creates (its source, fee and
// shape) with the real toolbox and never signs it: what a stop between
// Withdraw's CreateAction and SignAction leaves behind.
func unsignedWithdrawal(t *testing.T, nw *NodeWallet) {
	t.Helper()
	unsignedWithdrawalWith(t, nw, []string{withdrawOriginator, nodeaction.Label}, withdrawOriginator)
}

// unsignedWithdrawalWith is unsignedWithdrawal with the labels and originator
// the caller chooses (an operator's action carries no node label), returning
// what signing it needs.
func unsignedWithdrawalWith(t *testing.T, nw *NodeWallet, labels []string, originator string) (*sdk.CreateActionResult, sdk.Output, EarningsDerivation) {
	t.Helper()
	ctx := context.Background()
	lockingScript, _, _, err := nw.withdrawDestination(ctx, WithdrawRequest{Address: withdrawTestAddress(t)})
	if err != nil {
		t.Fatal(err)
	}
	source, derivation, fee, err := nw.withdrawalSource(ctx, lockingScript)
	if err != nil {
		t.Fatal(err)
	}
	randomize, acceptDelayed, signAndProcess := false, false, false
	created, err := nw.inner.CreateAction(ctx, sdk.CreateActionArgs{
		Description: "Withdraw one earnings output",
		Inputs: []sdk.CreateActionInput{{
			Outpoint: source.Outpoint, InputDescription: "one isolated earnings output", UnlockingScriptLength: 106,
		}},
		Outputs: []sdk.CreateActionOutput{{
			LockingScript: lockingScript, Satoshis: source.Satoshis - fee, OutputDescription: "operator withdrawal",
		}},
		Labels:  labels,
		Options: &sdk.CreateActionOptions{RandomizeOutputs: &randomize, AcceptDelayedBroadcast: &acceptDelayed, SignAndProcess: &signAndProcess},
	}, originator)
	if err != nil {
		t.Fatal(err)
	}
	if created == nil || created.SignableTransaction == nil {
		t.Fatalf("the wallet returned no signable withdrawal: %+v", created)
	}
	return created, source, derivation
}

// unsignedActions lists the actions carrying label that the toolbox holds
// unsigned (status unsigned, zero txid).
func unsignedActions(t *testing.T, nw *NodeWallet, label string) []sdk.Action {
	t.Helper()
	includeInputs := true
	listed, err := nw.inner.ListActions(context.Background(), sdk.ListActionsArgs{
		Labels: []string{label}, IncludeInputs: &includeInputs,
	}, "anvil-scanner")
	if err != nil {
		t.Fatal(err)
	}
	var unsigned []sdk.Action
	for _, action := range listed.Actions {
		if action.Status == sdk.ActionStatusUnsigned || action.Txid == (chainhash.Hash{}) {
			unsigned = append(unsigned, action)
		}
	}
	return unsigned
}

// A sweep that stopped between CreateAction and SignAction leaves an unsigned
// action with no raw transaction; the known set must still be built.
func TestUnsignedSweepActionDoesNotFailTheKnownSet(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	ctx := context.Background()
	_, lock := liveDerivedPaymentScript(t, nw, "unsigned-sweep")
	coin := newScannerPaymentFixture(t, nw, lock, 20_000)
	outpoint := transaction.Outpoint{Txid: *coin.tx.TxID(), Index: coin.utxo.TxPos}
	_, err := nw.inner.CreateAction(ctx, sdk.CreateActionArgs{
		Description: "Import P2PKH UTXO",
		InputBEEF:   coin.beef,
		Inputs: []sdk.CreateActionInput{{
			Outpoint: outpoint, InputDescription: "fund wallet from P2PKH", UnlockingScriptLength: 108,
		}},
		Labels:  []string{sweepLabel},
		Options: &sdk.CreateActionOptions{TrustSelf: sdk.TrustSelfKnown},
	}, "anvil-scanner")
	if err != nil {
		t.Fatal(err)
	}
	if unsigned := unsignedActions(t, nw, sweepLabel); len(unsigned) != 1 {
		t.Fatalf("unsigned sweep actions = %d, want the one just created", len(unsigned))
	}
	known, err := nw.scanner.buildKnownSet(ctx)
	if err != nil {
		t.Fatalf("the known set failed on an unsigned sweep: %v", err)
	}
	// The toolbox lists the unsigned action's own change output in default
	// under a zero txid; no coin on chain has one, so the entry is idle. The
	// swept coin is not wallet-owned and must not be claimed as known.
	for entry := range known {
		if entry != zeroTxID+":0" {
			t.Fatalf("known set = %v, want nothing but the toolbox's zero-txid change row", known)
		}
	}
}

// A withdrawal that stopped between CreateAction and SignAction reserved an
// earnings output; the known set carries it, the scan inserts nothing for it.
func TestUnsignedWithdrawalKeepsItsReservedInputKnown(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	ctx := context.Background()
	payment, txid := insertedEarning(t, nw, "unsigned-withdrawal")
	unsignedWithdrawal(t, nw)

	unsigned := unsignedActions(t, nw, withdrawOriginator)
	if len(unsigned) != 1 {
		t.Fatalf("unsigned withdrawal actions = %d, want one", len(unsigned))
	}
	// Recorded for the ledger: the toolbox lists an action's inputs only from
	// its raw transaction (list_actions_mapping.go mapInputsToAction), which an
	// unsigned action has not got.
	t.Logf("ListActions with inputs for the unsigned withdrawal returned %d inputs", len(unsigned[0].Inputs))
	// The toolbox lists spendable outputs only (repo/outputs.go:197-199), so
	// the reserved coin is not in the basket read; the known set must still
	// carry it.
	earnings, err := ListAllOutputs(ctx, nw.inner, sdk.ListOutputsArgs{Basket: EarningsBasket}, "anvil-scanner")
	if err != nil || len(earnings.Outputs) != 0 {
		t.Fatalf("earnings while reserved = %+v error=%v, want unlisted", earnings, err)
	}

	known, err := nw.scanner.buildKnownSet(ctx)
	if err != nil {
		t.Fatalf("the known set failed on an unsigned withdrawal: %v", err)
	}
	if !known[fmt.Sprintf("%s:0", txid)] {
		t.Fatalf("known set = %v, want the reserved outpoint %s:0", known, txid)
	}
	setScannerFixtures(t, nw.scanner, payment)
	result, err := nw.scanner.Scan(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if result.Internalized != 0 || result.AlreadyKnown != 1 || result.Errors != 0 {
		t.Fatalf("scan with a reserved earning = %+v, want it already known", result)
	}
	for _, basket := range []string{"default", EarningsBasket, BondBasket} {
		listed, err := ListAllOutputs(ctx, nw.inner, sdk.ListOutputsArgs{Basket: basket}, "anvil-scanner")
		if err != nil || len(listed.Outputs) != 0 {
			t.Fatalf("%s after the scan = %+v error=%v, want nothing inserted", basket, listed, err)
		}
	}
}

// An unsigned node action is failed when the wallet opens, and the output it reserved is spendable again.
func TestAbandonedUnsignedActionIsAbortedAtStartup(t *testing.T) {
	nw, reopen, _ := newRestartableStorageBroadcastWallet(t)
	ctx := context.Background()
	_, txid := insertedEarning(t, nw, "abandoned-withdrawal")
	unsignedWithdrawal(t, nw)
	if len(unsignedActions(t, nw, withdrawOriginator)) != 1 {
		t.Fatal("no unsigned withdrawal to abandon")
	}
	nw.Close()

	reopened := reopen()

	if unsigned := unsignedActions(t, reopened, withdrawOriginator); len(unsigned) != 0 {
		t.Fatalf("unsigned withdrawal actions after the restart = %d, want none (aborted)", len(unsigned))
	}
	earnings, err := ListAllOutputs(ctx, reopened.inner, sdk.ListOutputsArgs{Basket: EarningsBasket}, "anvil-scanner")
	if err != nil {
		t.Fatal(err)
	}
	if len(earnings.Outputs) != 1 || earnings.Outputs[0].Outpoint.Txid.String() != txid || !earnings.Outputs[0].Spendable {
		t.Fatalf("earnings after the restart = %+v, want %s:0 spendable again", earnings.Outputs, txid)
	}
	known, err := reopened.scanner.buildKnownSet(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(known) != 1 || !known[fmt.Sprintf("%s:0", txid)] {
		t.Fatalf("known set after the restart = %v, want only the freed earning", known)
	}
}
