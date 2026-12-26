package wallet

import (
	"context"

	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// AdvertBroadcaster checks wallet-owned automatic adverts immediately before
// the common walk, including each retry of journaled bytes.
type AdvertBroadcaster struct {
	nodepost.Broadcaster
	Wallet *NodeWallet
	Verify func(ctx context.Context, outpoint, retryTxID string) []byte
}

// advertBroadcastCheckTimeout bounds each input's Verify. The posting pass
// (nodepost.Poster.Process) holds its journal lock through this check, so it
// keeps v3.10.2's strict-check limit: a 429 hold ending within it is waited
// out, a longer one refuses now and the poster re-posts at the next block.
const advertBroadcastCheckTimeout = spendwatch.CheckWithoutDeadlineTimeout

func (b AdvertBroadcaster) BroadcastBEEFThroughWalk(ctx context.Context, signed []byte) (*txrelay.BroadcastResult, error) {
	tx, err := transaction.NewTransactionFromBEEF(signed)
	if err != nil {
		return nil, nodepost.ErrInput
	}
	id := tx.TxID().String()
	automatic, err := b.Wallet.IsAutomaticAdvert(ctx, id)
	if err != nil {
		return nil, nodepost.ErrInput
	}
	if automatic {
		for _, input := range tx.Inputs {
			if input.SourceTXID == nil {
				return nil, nodepost.ErrInput
			}
			coin := transaction.Outpoint{Txid: *input.SourceTXID, Index: input.SourceTxOutIndex}
			checkCtx, cancel := context.WithTimeout(ctx, advertBroadcastCheckTimeout)
			beef := b.Verify(checkCtx, coin.String(), id)
			cancel()
			if len(beef) == 0 {
				return nil, ErrAdvertFunding
			}
		}
	}
	return b.Broadcaster.BroadcastBEEFThroughWalk(ctx, signed)
}
