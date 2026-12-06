package wallet

import (
	"context"
	"testing"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

// An unsigned action an operator created through POST /wallet/create-action
// (originator "anvil", no node label) survives the node's startup abort: it
// stays unsigned across a restart with its input reserved, and, in the process
// that holds its pending-sign state, the abort leaves it signable. (The
// toolbox keeps that pending-sign state in memory, so after a restart the
// operator can only abort the action by its reference; the node never does.)
func TestOperatorUnsignedActionSurvivesNodeAbortAndRestart(t *testing.T) {
	nw, reopen, _ := newRestartableStorageBroadcastWallet(t)
	ctx := context.Background()
	_, txid := insertedEarning(t, nw, "operator-action")
	created, source, derivation := unsignedWithdrawalWith(t, nw, []string{"operator advanced action"}, "anvil")
	reference := created.SignableTransaction.Reference

	aborted, err := nw.AbortNodeUnsignedActions(ctx)
	if err != nil || aborted != 0 {
		t.Fatalf("node abort = %d, error=%v, want it to leave the operator's action", aborted, err)
	}
	tx, err := transaction.NewTransactionFromBEEF(created.SignableTransaction.Tx)
	if err != nil {
		t.Fatal(err)
	}
	tx.Inputs[0].SetSourceTxOutput(&transaction.TransactionOutput{Satoshis: source.Satoshis, LockingScript: script.NewFromBytes(source.LockingScript)})
	unlocking, err := nw.signEarningsInput(ctx, tx, source.LockingScript, derivation)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := nw.inner.SignAction(ctx, sdk.SignActionArgs{
		Reference: reference,
		Spends:    map[uint32]sdk.SignActionSpend{0: {UnlockingScript: unlocking}},
	}, "anvil")
	if err != nil || signed == nil || len(signed.Tx) == 0 {
		t.Fatalf("signing the operator's action after the node abort: %+v error=%v", signed, err)
	}

	// A second operator action, left unsigned across a restart, stays unsigned.
	_, _ = insertedEarning(t, nw, "operator-second")
	second, _, _ := unsignedWithdrawalWith(t, nw, []string{"operator advanced action"}, "anvil")
	nw.Close()
	reopened := reopen()
	rows, err := reopened.provider.TransactionEntity().Read().Reference().Equals(string(second.SignableTransaction.Reference)).Find(ctx)
	if err != nil || len(rows) != 1 || rows[0].Status != "unsigned" {
		t.Fatalf("operator action after the restart (earning %s) = %+v error=%v, want it still unsigned", txid, rows, err)
	}
}

// A node-labelled unsigned action left by a stop is aborted at the next start
// by reference, and an operator's unsigned action beside it is left alone.
func TestNodeUnsignedActionIsAbortedAndOperatorsIsKept(t *testing.T) {
	nw, reopen, _ := newRestartableStorageBroadcastWallet(t)
	ctx := context.Background()
	_, firstTxid := insertedEarning(t, nw, "node-action")
	unsignedWithdrawal(t, nw)
	_, secondTxid := insertedEarning(t, nw, "operator-beside")
	operator, _, _ := unsignedWithdrawalWith(t, nw, []string{"operator advanced action"}, "anvil")
	nw.Close()

	reopened := reopen()
	if unsigned := unsignedActions(t, reopened, withdrawOriginator); len(unsigned) != 0 {
		t.Fatalf("node unsigned actions after the restart = %d, want none", len(unsigned))
	}
	earnings, err := ListAllOutputs(ctx, reopened.inner, sdk.ListOutputsArgs{Basket: EarningsBasket}, "anvil-scanner")
	if err != nil {
		t.Fatal(err)
	}
	if len(earnings.Outputs) != 1 || earnings.Outputs[0].Outpoint.Txid.String() != firstTxid || !earnings.Outputs[0].Spendable {
		t.Fatalf("earnings after the restart = %+v, want only %s spendable again (not %s)", earnings.Outputs, firstTxid, secondTxid)
	}
	rows, err := reopened.provider.TransactionEntity().Read().Reference().Equals(string(operator.SignableTransaction.Reference)).Find(ctx)
	if err != nil || len(rows) != 1 || rows[0].Status != "unsigned" {
		t.Fatalf("operator action after the restart = %+v error=%v, want it unsigned", rows, err)
	}
}
