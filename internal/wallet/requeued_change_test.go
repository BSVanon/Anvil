package wallet

import (
	"context"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/script"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// changeUTXOStatuses returns the spendable-tier status of every change output
// the wallet holds for one transaction.
func changeUTXOStatuses(t *testing.T, nw *NodeWallet, txid string) []wdk.UTXOStatus {
	t.Helper()
	provider := nw.storage.(*storage.Provider)
	outputs, err := provider.OutputsEntity().Read().TxID().Equals(txid).Find(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var statuses []wdk.UTXOStatus
	for _, output := range outputs {
		if !output.Change {
			continue
		}
		utxos, err := provider.UserUTXOEntity().Read().OutputID().Equals(output.ID).Find(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		for _, utxo := range utxos {
			statuses = append(statuses, utxo.Status)
		}
	}
	if len(statuses) == 0 {
		t.Fatalf("transaction %s has no change utxo", txid)
	}
	return statuses
}

func requireChangeStatus(t *testing.T, nw *NodeWallet, txid string, want wdk.UTXOStatus) {
	t.Helper()
	for _, got := range changeUTXOStatuses(t, nw, txid) {
		if got != want {
			t.Fatalf("change utxo status=%s, want %s", got, want)
		}
	}
}

// tryNonDelayedSpend asks the wallet for a non-delayed CreateAction. A nil
// error means the wallet found funds for it.
func tryNonDelayedSpend(nw *NodeWallet) error {
	lock, _ := script.NewFromHex("76a9140000000000000000000000000000000000000000ac")
	delayed := false
	_, err := nw.inner.CreateAction(context.Background(), sdk.CreateActionArgs{
		Description: "requeued change spend",
		Outputs: []sdk.CreateActionOutput{{
			LockingScript: []byte(*lock), Satoshis: 1000, OutputDescription: "test payment",
		}},
		Options: &sdk.CreateActionOptions{AcceptDelayedBroadcast: &delayed},
	}, "anvil")
	return err
}

// A transaction the network lost and the wallet requeued keeps its change out
// of the next non-delayed CreateAction. A bare acceptance by the node's
// broadcaster (SEEN_ON_NETWORK on its own submit) is not the evidence that
// promotes it: only an event the toolbox reads as network evidence does. The
// node feeds the toolbox no such events itself, and this test wires no chain
// evidence (so AnvilServices.GetStatusForTxIDs answers an error and the
// re-check cannot confirm), so it drives the toolbox's own entry point to
// reach the requeue state.
func TestRequeuedChangeIsNotSpendableUntilEvidence(t *testing.T) {
	nw, state := newStorageBroadcastWallet(t)
	fundStorageWallet(t, nw)
	state.Store(storageAnswerAccepted)
	provider := nw.storage.(*storage.Provider)

	txid := sendFromStorageWallet(t, nw)
	if got := storageTransactionStatus(t, nw, txid); got != wdk.TxStatusUnproven {
		t.Fatalf("accepted transaction status=%s, want unproven", got)
	}
	requireChangeStatus(t, nw, txid, wdk.UTXOStatusUnproven)

	// The network loses the transaction and the re-check cannot confirm a double spend.
	ctx := context.Background()
	if _, err := provider.ProcessExternalTxStatusUpdate(ctx, wdk.BroadcastStatusEvent{TxID: txid, Status: "REJECTED"}); err != nil {
		t.Fatal(err)
	}
	if got := storageTransactionStatus(t, nw, txid); got != wdk.TxStatusSending {
		t.Fatalf("requeued transaction status=%s, want sending", got)
	}
	requireChangeStatus(t, nw, txid, wdk.UTXOStatusSending)
	if err := tryNonDelayedSpend(nw); err == nil {
		t.Fatal("a non-delayed CreateAction spent the change of a requeued transaction")
	}

	// The node's broadcaster accepts the rebroadcast; acceptance alone promotes nothing.
	if _, err := provider.SendWaitingTransactions(ctx, -time.Minute); err != nil {
		t.Fatal(err)
	}
	if got := storageTransactionStatus(t, nw, txid); got != wdk.TxStatusSending {
		t.Fatalf("accepted rebroadcast status=%s, want sending", got)
	}
	requireChangeStatus(t, nw, txid, wdk.UTXOStatusSending)
	if err := tryNonDelayedSpend(nw); err == nil {
		t.Fatal("a non-delayed CreateAction spent the change after a bare rebroadcast acceptance")
	}

	// Network evidence promotes it, and the change funds the next action.
	if _, err := provider.ProcessExternalTxStatusUpdate(ctx, wdk.BroadcastStatusEvent{TxID: txid, Status: "SEEN_ON_NETWORK"}); err != nil {
		t.Fatal(err)
	}
	if got := storageTransactionStatus(t, nw, txid); got != wdk.TxStatusUnproven {
		t.Fatalf("transaction status after evidence=%s, want unproven", got)
	}
	requireChangeStatus(t, nw, txid, wdk.UTXOStatusUnproven)
	if err := tryNonDelayedSpend(nw); err != nil {
		t.Fatalf("the change is not spendable after network evidence: %v", err)
	}
}

// The output listing the node reports (health check, balance) counts a
// requeued transaction's 'sending' change; only funding skips it.
func TestRequeuedChangeStaysListed(t *testing.T) {
	nw, state := newStorageBroadcastWallet(t)
	fundStorageWallet(t, nw)
	state.Store(storageAnswerAccepted)
	txid := sendFromStorageWallet(t, nw)
	before := nw.SpendableOutputCount()
	if _, err := nw.storage.(*storage.Provider).ProcessExternalTxStatusUpdate(context.Background(), wdk.BroadcastStatusEvent{TxID: txid, Status: "REJECTED"}); err != nil {
		t.Fatal(err)
	}
	requireChangeStatus(t, nw, txid, wdk.UTXOStatusSending)
	if after := nw.SpendableOutputCount(); after != before || after == 0 {
		t.Fatalf("listed outputs before=%d after=%d, want equal and nonzero", before, after)
	}
}
