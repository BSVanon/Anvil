package main

import (
	"context"

	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/BSVanon/Anvil/internal/wallet"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type advertFundingProofs struct {
	headers nodepost.PostingHeaders
	proofs  nodepost.ProofFetcher
	spends  interface {
		CheckUnspentEverywhereDetailed(context.Context, string, string) (bool, spendwatch.StrictRefusal)
	}
}

// advertProofInvalid is check's class for a coin whose mining proof does not
// hold against local headers.
const advertProofInvalid = "proof_invalid"

func (v advertFundingProofs) verify(ctx context.Context, coin, retryTxID string) []byte {
	beef, _ := v.check(ctx, coin, retryTxID)
	return beef
}

// check is verify with the class of a refusal, and the provider when the
// strict spend check refused.
func (v advertFundingProofs) check(ctx context.Context, coin, retryTxID string) ([]byte, spendwatch.StrictRefusal) {
	refused := func(reason string) ([]byte, spendwatch.StrictRefusal) {
		if ctx.Err() != nil {
			reason = spendwatch.ReasonTimeout
		}
		return nil, spendwatch.StrictRefusal{Reason: reason}
	}
	if v.headers == nil || v.proofs == nil || v.spends == nil {
		return refused(spendwatch.ReasonNotEnoughProviders)
	}
	outpoint, err := transaction.OutpointFromString(coin)
	if err != nil {
		return refused(spendwatch.StatusUnknown)
	}
	id := outpoint.Txid.String()
	beef, _, err := v.proofs.FetchBEEFQuiet(ctx, id)
	if err != nil {
		return refused(spendwatch.ReasonSourceNotFound)
	}
	tx, err := transaction.NewTransactionFromBEEF(beef)
	if err != nil || *tx.TxID() != outpoint.Txid || uint64(outpoint.Index) >= uint64(len(tx.Outputs)) ||
		tx.MerklePath == nil || tx.MerklePath.BlockHeight == 0 {
		return refused(advertProofInvalid)
	}
	valid, err := tx.MerklePath.Verify(ctx, tx.TxID(), v.headers)
	if err != nil || !valid {
		return refused(advertProofInvalid)
	}
	if unspent, refusal := v.spends.CheckUnspentEverywhereDetailed(ctx, coin, retryTxID); !unspent {
		return nil, refusal
	}
	valid, err = tx.MerklePath.Verify(ctx, tx.TxID(), v.headers)
	if err != nil || !valid || ctx.Err() != nil {
		return refused(advertProofInvalid)
	}
	return beef, spendwatch.StrictRefusal{}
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
