package main

import (
	"context"

	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/wallet"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type advertFundingProofs struct {
	headers nodepost.PostingHeaders
	proofs  nodepost.ProofFetcher
	spends  interface {
		CheckUnspentEverywhere(context.Context, string, string) bool
	}
}

func (v advertFundingProofs) verify(ctx context.Context, coin, retryTxID string) []byte {
	if v.headers == nil || v.proofs == nil || v.spends == nil {
		return nil
	}
	outpoint, err := transaction.OutpointFromString(coin)
	if err != nil {
		return nil
	}
	id := outpoint.Txid.String()
	beef, _, err := v.proofs.FetchBEEFQuiet(ctx, id)
	if err != nil {
		return nil
	}
	tx, err := transaction.NewTransactionFromBEEF(beef)
	if err != nil || *tx.TxID() != outpoint.Txid || uint64(outpoint.Index) >= uint64(len(tx.Outputs)) ||
		tx.MerklePath == nil || tx.MerklePath.BlockHeight == 0 {
		return nil
	}
	valid, err := tx.MerklePath.Verify(ctx, tx.TxID(), v.headers)
	if err != nil || !valid || !v.spends.CheckUnspentEverywhere(ctx, coin, retryTxID) {
		return nil
	}
	valid, err = tx.MerklePath.Verify(ctx, tx.TxID(), v.headers)
	if err != nil || !valid || ctx.Err() != nil {
		return nil
	}
	return beef
}

func advertInputs(tx *transaction.Transaction) []string {
	if tx == nil || len(tx.Inputs) == 0 {
		return nil
	}
	coins := make([]string, 0, len(tx.Inputs))
	for _, input := range tx.Inputs {
		if input.SourceTXID == nil {
			return nil
		}
		coins = append(coins, (transaction.Outpoint{Txid: *input.SourceTXID, Index: input.SourceTxOutIndex}).String())
	}
	return coins
}

func (a *automaticAdverts) checkDelivery(ctx context.Context, candidate nodepost.Candidate) error {
	if a == nil {
		return nodepost.ErrPending
	}
	for _, coin := range candidate.Funding {
		if len(a.proofs.verify(ctx, coin, candidate.TxID)) == 0 {
			return wallet.ErrAdvertFunding
		}
	}
	return nil
}
