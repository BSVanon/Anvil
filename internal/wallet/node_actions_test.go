package wallet

import (
	"context"
	"testing"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

// requireEarningsSpendable fails unless every txid listed is a spendable
// earnings output of nw.
func requireEarningsSpendable(t *testing.T, nw *NodeWallet, txids ...string) {
	t.Helper()
	earnings, err := ListAllOutputs(context.Background(), nw.inner, sdk.ListOutputsArgs{Basket: EarningsBasket}, "anvil-scanner")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range txids {
		found := false
		for _, output := range earnings.Outputs {
			if output.Outpoint.Txid.String() == want && output.Spendable {
				found = true
			}
		}
		if !found {
			t.Fatalf("earnings = %+v, want %s spendable", earnings.Outputs, want)
		}
	}
}

// An unsigned action an operator created through POST /wallet/create-action
// (originator "anvil", no node label) is left by the runtime node abort and
// still signs in the process that holds its pending-sign state. At the next
// start the toolbox's in-memory pending-sign state is gone, so the startup
// abort releases it: the row is no longer unsigned and its input is spendable.
func TestOperatorUnsignedActionSignsBeforeRestartAndIsReleasedAfter(t *testing.T) {
	nw, reopen, _ := newRestartableStorageBroadcastWallet(t)
	ctx := context.Background()
	_, txid := insertedEarning(t, nw, "operator-action")
	created, source, derivation := unsignedWithdrawalWith(t, nw, []string{"operator advanced action"}, "anvil")
	reference := created.SignableTransaction.Reference

	aborted, err := nw.AbortNodeUnsignedActions(ctx, 0)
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

	// A second operator action, left unsigned across a restart, is released.
	_, secondTxid := insertedEarning(t, nw, "operator-second")
	second, _, _ := unsignedWithdrawalWith(t, nw, []string{"operator advanced action"}, "anvil")
	nw.Close()
	reopened := reopen()
	rows, err := reopened.provider.TransactionEntity().Read().Reference().Equals(string(second.SignableTransaction.Reference)).Find(ctx)
	if err != nil || len(rows) != 1 || rows[0].Status == "unsigned" {
		t.Fatalf("operator action after the restart (earning %s) = %+v error=%v, want it no longer unsigned", txid, rows, err)
	}
	requireEarningsSpendable(t, reopened, secondTxid)
}

// An unsigned action left by a stop, the node's or an operator's, is aborted at
// the next start by reference and its input is spendable again.
func TestUnsignedActionsOfNodeAndOperatorAreAbortedAtRestart(t *testing.T) {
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
	requireEarningsSpendable(t, reopened, firstTxid, secondTxid)
	rows, err := reopened.provider.TransactionEntity().Read().Reference().Equals(string(operator.SignableTransaction.Reference)).Find(ctx)
	if err != nil || len(rows) != 1 || rows[0].Status == "unsigned" {
		t.Fatalf("operator action after the restart = %+v error=%v, want it aborted", rows, err)
	}
}
