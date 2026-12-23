package wallet

import (
	"context"

	"github.com/BSVanon/Anvil/internal/nodeaction"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk/primitives"
)

// AdvertWithdrawalState reads the exact outgoing wallet action. ListActions
// omits aborted rows and cannot identify an unsigned action by reference.
func (nw *NodeWallet) AdvertWithdrawalState(ctx context.Context, ref []byte, txid *chainhash.Hash, label string) string {
	action := nw.advertWithdrawalAction(ctx, ref, label)
	if action == nil {
		return ""
	}
	switch action.Status {
	case wdk.TxStatusAborted, wdk.TxStatusUnsigned:
		return string(action.Status)
	}
	if txid == nil || action.TxID == nil || *action.TxID != txid.String() {
		return ""
	}
	if action.Status == wdk.TxStatusNoSend {
		return string(action.Status)
	}
	known, err := nw.reconcileStore().KnownTxs(ctx, []string{*action.TxID})
	if err != nil || known[*action.TxID] == nil {
		return ""
	}
	status := known[*action.TxID].Status
	if action.Status == wdk.TxStatusCompleted && status == wdk.ProvenTxStatusCompleted ||
		action.Status == wdk.TxStatusFailed && status == wdk.ProvenTxStatusDoubleSpend {
		return "settled"
	}
	return ""
}

// AdvertWithdrawalSigned rebuilds the signed Atomic BEEF from the exact local
// noSend action when only its reference survived in the withdrawal journal.
func (nw *NodeWallet) AdvertWithdrawalSigned(ctx context.Context, ref []byte, label string) ([]byte, *chainhash.Hash) {
	action := nw.advertWithdrawalAction(ctx, ref, label)
	if action == nil || action.Status != wdk.TxStatusNoSend || action.TxID == nil {
		return nil, nil
	}
	known, err := nw.reconcileStore().KnownTxs(ctx, []string{*action.TxID})
	item := known[*action.TxID]
	if err != nil || item == nil || item.Status != wdk.ProvenTxStatusNoSend || item.WasBroadcast {
		return nil, nil
	}
	id, err := chainhash.NewHashFromHex(*action.TxID)
	if err != nil || id.String() != *action.TxID {
		return nil, nil
	}
	// The toolbox assembles both the saved advert inputs and the wallet parents
	// it stored separately. Keep this read local and avoid importing any proofs.
	beef, err := nw.provider.GetBeefForTransaction(ctx, *action.TxID, wdk.StorageGetBeefOptions{
		IgnoreServices: true, IgnoreNewProven: true,
	})
	if err != nil || beef == nil {
		return nil, nil
	}
	if tx := beef.FindTransactionByHash(id); tx == nil || !tx.TxID().Equal(*id) {
		return nil, nil
	}
	raw, err := beef.AtomicBytes(id)
	if err != nil {
		return nil, nil
	}
	return raw, id
}

func (nw *NodeWallet) advertWithdrawalAction(ctx context.Context, ref []byte, label string) *entity.Transaction {
	rows, err := nw.provider.TransactionEntity().Read().Reference().Equals(string(ref)).
		IsOutgoing().Equals(true).Labels().ContainAll(nodeaction.Label, string(primitives.NewIdentifier(label))).Find(ctx)
	if err != nil || len(rows) != 1 {
		return nil
	}
	return rows[0]
}
