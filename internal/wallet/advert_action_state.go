package wallet

import (
	"bytes"
	"context"
	"slices"

	"github.com/BSVanon/Anvil/internal/nodeaction"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk/primitives"
)

func (nw *NodeWallet) IsAutomaticAdvert(ctx context.Context, txid string) (bool, error) {
	rows, err := nw.provider.TransactionEntity().Read().TxID().Equals(txid).IsOutgoing().Equals(true).
		Labels().ContainAll(nodeaction.AutomaticAdvertLabel).Find(ctx)
	return len(rows) != 0, err
}

// The wallet can finish signing before the poster checkpoints the bytes.
// Look up an explicit parent in that window before allocating any inputs.
func (nw *NodeWallet) isParkedAdvertAction(ctx context.Context, txid string) (bool, error) {
	rows, err := nw.provider.TransactionEntity().Read().TxID().Equals(txid).IsOutgoing().Equals(true).Find(ctx)
	if err != nil {
		return false, err
	}
	manual := string(primitives.NewIdentifier(nodeaction.ManualAdvertLabel))
	for _, row := range rows {
		if row.Status != wdk.TxStatusCompleted &&
			(slices.Contains(row.Labels, nodeaction.AutomaticAdvertLabel) ||
				slices.Contains(row.Labels, manual) && slices.Contains(row.Labels, nodeaction.Label)) {
			return true, nil
		}
	}
	return false, nil
}

func (nw *NodeWallet) advertActionByReference(ctx context.Context, reference string) (*entity.Transaction, error) {
	rows, err := nw.provider.TransactionEntity().Read().Reference().Equals(reference).IsOutgoing().Equals(true).
		Labels().ContainAll(nodeaction.AutomaticAdvertLabel).Find(ctx)
	if err != nil || len(rows) != 1 {
		return nil, errAdvertState
	}
	return rows[0], nil
}

// ReadAutomaticAdvert retrieves the exact signed subject from the wallet,
// with its original supporting BEEF, after the posting or delivery restart.
func (nw *NodeWallet) ReadAutomaticAdvert(ctx context.Context, reference string) (nodepost.Candidate, wdk.TxStatus, error) {
	row, err := nw.advertActionByReference(ctx, reference)
	if err != nil {
		return nodepost.Candidate{}, "", err
	}
	if row.TxID == nil || row.Status == wdk.TxStatusAborted || row.Status == wdk.TxStatusFailed {
		return nodepost.Candidate{}, row.Status, nil
	}
	known, err := nw.reconcileStore().KnownTxs(ctx, []string{*row.TxID})
	if err != nil || known[*row.TxID] == nil {
		return nodepost.Candidate{}, row.Status, errAdvertState
	}
	beef, err := signedAdvertBEEF(known[*row.TxID].InputBEEF, known[*row.TxID].RawTx, *row.TxID)
	if err != nil {
		return nodepost.Candidate{}, row.Status, err
	}
	return nodepost.Candidate{TxID: *row.TxID, Reference: reference, Signed: beef}, row.Status, nil
}

// ReadSettledAdvertReplacement follows the original funding claim to the
// winning wallet action. Recovery preserves every non-change output.
func (nw *NodeWallet) ReadSettledAdvertReplacement(ctx context.Context, reference, coin string) (nodepost.Candidate, error) {
	var none nodepost.Candidate
	original, err := nw.advertActionByReference(ctx, reference)
	if err != nil || original.TxID == nil || original.Status != wdk.TxStatusFailed {
		return none, errAdvertState
	}
	input, err := nw.advertCoin(ctx, original.UserID, coin)
	if err != nil {
		return none, err
	}
	if input.SpentBy == nil || *input.SpentBy == original.ID {
		return none, nil
	}
	rows, err := nw.provider.TransactionEntity().Read().ID(*input.SpentBy).Find(ctx)
	if err != nil || len(rows) != 1 {
		return none, errAdvertState
	}
	winner := rows[0]
	if winner.UserID != original.UserID || winner.TxID == nil || !winner.IsOutgoing ||
		winner.Status != wdk.TxStatusCompleted || !slices.Contains(winner.Labels, nodeaction.AutomaticAdvertLabel) {
		return none, nil
	}
	known, err := nw.reconcileStore().KnownTxs(ctx, []string{*original.TxID, *winner.TxID})
	if err != nil || known[*original.TxID] == nil || known[*winner.TxID] == nil ||
		known[*original.TxID].Status != wdk.ProvenTxStatusDoubleSpend || known[*winner.TxID].Status != wdk.ProvenTxStatusCompleted {
		return none, errAdvertState
	}
	payments := make([][]sdk.CreateActionOutput, 0, 2)
	var winningTx *transaction.Transaction
	for _, action := range []*entity.Transaction{original, winner} {
		tx, err := transaction.NewTransactionFromBytes(known[*action.TxID].RawTx)
		if err != nil || tx.TxID().String() != *action.TxID || len(tx.Inputs) != 1 || tx.Inputs[0].SourceTXID == nil ||
			(transaction.Outpoint{Txid: *tx.Inputs[0].SourceTXID, Index: tx.Inputs[0].SourceTxOutIndex}).String() != coin {
			return none, errAdvertState
		}
		outputs, err := nw.advertOutputs(ctx, action.ID)
		if err != nil {
			return none, err
		}
		var change []nodepost.Change
		for _, output := range outputs {
			if output.Change {
				change = append(change, nodepost.Change{Index: output.Vout})
			}
		}
		payments = append(payments, advertPaymentOutputs(tx, change))
		winningTx = tx
	}
	if len(payments[0]) == 0 || !slices.EqualFunc(payments[0], payments[1], func(a, b sdk.CreateActionOutput) bool {
		return a.Satoshis == b.Satoshis && bytes.Equal(a.LockingScript, b.LockingScript)
	}) {
		return none, nil
	}
	winningTx.MerklePath, err = transaction.NewMerklePathFromBinary(known[*winner.TxID].MerklePath)
	if err != nil {
		return none, errAdvertState
	}
	beef, err := winningTx.AtomicBEEF(false)
	if err != nil {
		return none, errAdvertState
	}
	return nodepost.Candidate{TxID: *winner.TxID, Reference: winner.Reference, Signed: beef}, nil
}

func signedAdvertBEEF(ancestors, raw []byte, id string) ([]byte, error) {
	beef, err := transaction.NewBeefFromBytes(ancestors)
	if err != nil {
		return nil, errAdvertState
	}
	entry, err := beef.MergeRawTx(raw, nil)
	if err != nil || entry.Transaction.TxID().String() != id {
		return nil, errAdvertState
	}
	return beef.AtomicBytes(entry.Transaction.TxID())
}

// AbortUnsharedAdvert is for an action whose reference was kept before signing
// and whose caller proved that its bytes were never shared. Keep the reference
// until the wallet positively confirms cleanup.
func (nw *NodeWallet) AbortUnsharedAdvert(ctx context.Context, reference string) error {
	row, err := nw.advertActionByReference(ctx, reference)
	if err != nil {
		return err
	}
	if row.Status == wdk.TxStatusAborted {
		return nil
	}
	if row.Status != wdk.TxStatusUnsigned && row.Status != wdk.TxStatusNoSend {
		return errAdvertState
	}
	result, err := nw.inner.AbortAction(ctx, sdk.AbortActionArgs{Reference: []byte(reference)}, "anvil")
	if err != nil || result == nil || !result.Aborted {
		return errAdvertState
	}
	return nil
}
