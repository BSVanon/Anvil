package wallet

import (
	"context"
	"errors"

	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

const advertUnlockingLength = 108

type advertInputSigner interface {
	Sign(*transaction.Transaction, uint32) (*script.Script, error)
}

// signExplicitAdvert leaves a wallet action parked with noSend. keep must save
// the reference before signing, so the caller can resolve a crash or refusal.
func signExplicitAdvert(ctx context.Context, w sdk.Interface, args sdk.CreateActionArgs,
	source *transaction.TransactionOutput, signer advertInputSigner, sequence *uint32, keep func([]byte) error,
) (nodepost.Candidate, error) {
	noSend, disabled := true, false
	args.Options = &sdk.CreateActionOptions{NoSend: &noSend, SignAndProcess: &disabled, RandomizeOutputs: &disabled}
	var candidate nodepost.Candidate
	result, err := w.CreateAction(ctx, args, "anvil")
	if result != nil && result.SignableTransaction != nil {
		candidate.Reference = string(result.SignableTransaction.Reference)
	}
	if candidate.Reference == "" {
		if errors.Is(err, wdk.ErrNotEnoughFunds) {
			return candidate, ErrAdvertFunding
		}
		return candidate, errAdvertState
	}
	if err := keep([]byte(candidate.Reference)); err != nil {
		return candidate, err
	}
	if err != nil {
		return candidate, errAdvertState
	}
	input := args.Inputs[0].Outpoint
	tx, err := transaction.NewTransactionFromBEEF(result.SignableTransaction.Tx)
	if err != nil || !hasOnlyAdvertInput(tx, input) {
		return candidate, errAdvertState
	}
	if sequence != nil {
		tx.Inputs[0].SequenceNumber = *sequence
	}
	tx.Inputs[0].SetSourceTxOutput(source)
	unlocking, err := signer.Sign(tx, 0)
	if err != nil {
		return candidate, errAdvertState
	}
	signed, err := w.SignAction(ctx, sdk.SignActionArgs{
		Reference: result.SignableTransaction.Reference,
		Spends:    map[uint32]sdk.SignActionSpend{0: {UnlockingScript: *unlocking, SequenceNumber: sequence}},
		Options:   &sdk.SignActionOptions{NoSend: &noSend},
	}, "anvil")
	if err != nil || signed == nil {
		return candidate, errAdvertState
	}
	tx, err = transaction.NewTransactionFromBEEF(signed.Tx)
	if err != nil || !hasOnlyAdvertInput(tx, input) || signed.Txid != *tx.TxID() {
		return candidate, errAdvertState
	}
	candidate.TxID, candidate.Signed, candidate.Funding = signed.Txid.String(), signed.Tx, []string{input.String()}
	return candidate, nil
}

func hasOnlyAdvertInput(tx *transaction.Transaction, input transaction.Outpoint) bool {
	return tx != nil && len(tx.Inputs) == 1 && tx.Inputs[0].SourceTXID != nil &&
		*tx.Inputs[0].SourceTXID == input.Txid && tx.Inputs[0].SourceTxOutIndex == input.Index
}
