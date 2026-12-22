package txrelay

import (
	"context"

	"github.com/bsv-blockchain/go-sdk/transaction"
)

// BroadcastBEEFThroughWalk submits the subject of saved BEEF through the
// configured broadcaster walk, keeping its ancestors available for EF.
func (b *Broadcaster) BroadcastBEEFThroughWalk(ctx context.Context, beef []byte) (*BroadcastResult, error) {
	if !b.ARCConfigured() {
		return b.BroadcastBEEF(beef)
	}
	tx, err := transaction.NewTransactionFromBEEF(beef)
	if err != nil {
		return nil, err
	}
	result, err := b.BroadcastToARCTxContextWithOptions(ctx, tx, SubmitOptions{ResolveDuplicates: true})
	if err != nil || !(result.Accepted || result.AlreadyKnown) {
		return result, err
	}
	_, err = b.BroadcastBEEF(beef)
	return result, err
}
