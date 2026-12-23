package wallet

import (
	"context"
	"maps"
	"slices"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

func (nw *NodeWallet) unconfirmedCredit(ctx context.Context, tx *entity.KnownTx) bool {
	if tx == nil || tx.BlockHeight != nil || len(tx.MerklePath) != 0 {
		return false
	}
	switch tx.Status {
	case wdk.ProvenTxStatusUnmined, wdk.ProvenTxStatusCallback, wdk.ProvenTxStatusUnconfirmed,
		wdk.ProvenTxStatusUnprocessed, wdk.ProvenTxStatusUnsent, wdk.ProvenTxStatusSending, wdk.ProvenTxStatusUnknown:
		if nw.services != nil {
			if id, err := chainhash.NewHashFromHex(tx.TxID); err == nil {
				if proof, _, err := nw.services.readStoredProof(ctx, id, tx.TxID); err == nil && proof != nil {
					return false
				}
			}
		}
		return true
	default:
		return false
	}
}

func (nw *NodeWallet) isUnconfirmedCredit(ctx context.Context, txid string) bool {
	known, err := nw.reconcileStore().KnownTxs(ctx, []string{txid})
	return err == nil && nw.unconfirmedCredit(ctx, known[txid])
}

// UnconfirmedBalance reports the locally credited, unmined part of the
// default-basket balance already read by doctor.
func (nw *NodeWallet) UnconfirmedBalance(ctx context.Context, credited map[string]uint64) (uint64, error) {
	const batchSize = 100
	var total uint64
	for batch := range slices.Chunk(slices.Collect(maps.Keys(credited)), batchSize) {
		known, err := nw.reconcileStore().KnownTxs(ctx, batch)
		if err != nil {
			return 0, err
		}
		for _, txid := range batch {
			if nw.unconfirmedCredit(ctx, known[txid]) {
				total += credited[txid]
			}
		}
	}
	return total, nil
}
