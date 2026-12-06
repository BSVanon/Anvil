package wallet

import (
	"context"
	"fmt"

	"github.com/BSVanon/Anvil/internal/nodeaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

const (
	nodeActionOriginator = "anvil-node"
	// nodeActionAbortPage bounds one read of the node's unsigned actions;
	// nodeActionAbortPages bounds the passes.
	nodeActionAbortPage  = 100
	nodeActionAbortPages = 10
)

// AbortNodeUnsignedActions aborts, by reference, every unsigned action that
// carries nodeaction.Label: an action the node created and a stop left between
// CreateAction and SignAction. The outputs it reserved are spendable again. It
// runs once at startup, before the node creates any action, so nothing it
// finds is in flight. An unsigned action without the label (an operator's, or
// one awaiting its signature from another process) is never touched. Returns
// the number aborted. The toolbox's ListActions reports an unsigned action
// with a zero txid and no reference, so the references are read from its
// transaction table (go-wallet-toolbox crud.Transaction), the same table the
// scanner already reads.
func (nw *NodeWallet) AbortNodeUnsignedActions(ctx context.Context) (int, error) {
	aborted := 0
	for pass := 0; pass < nodeActionAbortPages; pass++ {
		rows, err := nw.provider.TransactionEntity().Read().
			Status().Equals(wdk.TxStatusUnsigned).
			Labels().ContainAny(nodeaction.Label).
			Paged(nodeActionAbortPage, 0, false).
			Find(ctx)
		if err != nil {
			return aborted, fmt.Errorf("list the node's unsigned actions: %w", err)
		}
		before := aborted
		for _, row := range rows {
			if row == nil || row.Reference == "" {
				continue
			}
			result, err := nw.inner.AbortAction(ctx, sdk.AbortActionArgs{Reference: []byte(row.Reference)}, nodeActionOriginator)
			if err != nil {
				return aborted, fmt.Errorf("abort an unsigned node action: %w", err)
			}
			if result == nil || !result.Aborted {
				return aborted, fmt.Errorf("abort an unsigned node action: not aborted")
			}
			aborted++
		}
		if len(rows) < nodeActionAbortPage || aborted == before {
			return aborted, nil
		}
	}
	return aborted, nil
}
