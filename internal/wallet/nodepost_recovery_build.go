package wallet

import (
	"bytes"
	"context"
	"errors"
	"slices"

	"github.com/BSVanon/Anvil/internal/nodeaction"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/bsv-blockchain/go-sdk/overlay"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/pushdrop"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/brc29"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk/primitives"
)

type advertReplacementInput struct {
	coin     *entity.Output
	sequence uint32
	sign     func(*transaction.Transaction, uint32) (*script.Script, error)
}

// The replacement keeps the original's advert labels, so the wallet's advert
// action checks treat both candidates alike.
func advertReplacementLabels(labels []string) []string {
	if slices.Contains(labels, nodeaction.AutomaticAdvertLabel) {
		return []string{nodeaction.AutomaticAdvertLabel}
	}
	if slices.Contains(labels, nodeaction.Label) && slices.Contains(labels, string(primitives.NewIdentifier(nodeaction.ManualAdvertLabel))) {
		return []string{nodeaction.Label, nodeaction.ManualAdvertLabel}
	}
	return nil
}

func advertOutpoint(input *transaction.TransactionInput) transaction.Outpoint {
	return transaction.Outpoint{Txid: *input.SourceTXID, Index: input.SourceTxOutIndex}
}

func (nw *NodeWallet) prepareAdvertReplacement(ctx context.Context, c nodepost.Candidate, wif string, resuming bool) (func(context.Context, func(*nodepost.Candidate) error) (nodepost.Candidate, error), error) {
	change, err := nw.SnapshotChange(ctx, c)
	if err != nil || len(change) == 0 || !slices.Equal(change, c.Change) {
		return nil, errAdvertState
	}
	action, coins, err := nw.recoveryInputs(ctx, c)
	if err != nil {
		return nil, errAdvertState
	}
	held := nw.recoveryClaim(ctx, action.ID, coins)
	if !held {
		// A legacy single-coin marker can predate transactional release.
		if !resuming || len(coins) != 1 || coins[0].SpentBy != nil || !coins[0].Spendable {
			return nil, errAdvertState
		}
		claimed, err := nw.provider.OutputsEntity().Read().SpentBy().Equals(action.ID).Find(ctx)
		if err != nil || len(claimed) != 0 {
			return nil, errAdvertState
		}
	}
	original, err := transaction.NewTransactionFromBEEF(c.Signed)
	if err != nil || len(original.Inputs) != len(coins) {
		return nil, errAdvertState
	}
	noSend, sign := true, false
	args := sdk.CreateActionArgs{
		Description: action.Description, Version: &original.Version, LockTime: &original.LockTime,
		Options: &sdk.CreateActionOptions{NoSend: &noSend, SignAndProcess: &sign, RandomizeOutputs: &sign},
		Outputs: advertPaymentOutputs(original, change), Labels: advertReplacementLabels(action.Labels),
	}
	if len(coins) == 1 && len(args.Outputs) == 0 {
		return nil, errAdvertState
	}
	actionInputs, inputBEEF, inputs, err := nw.advertReplacementInputs(ctx, wif, original, coins)
	if err != nil {
		return nil, err
	}
	args.Inputs, args.InputBEEF = actionInputs, inputBEEF
	return func(ctx context.Context, checkpoint func(*nodepost.Candidate) error) (nodepost.Candidate, error) {
		if held {
			if err := nw.provider.Database.CreateRepositories().Outputs.RecreateSpentOutputs(ctx, action.ID); err != nil {
				return nodepost.Candidate{}, errAdvertState
			}
		}
		if err := checkpoint(nil); err != nil {
			if !held && errors.Is(err, nodepost.ErrReplacement) {
				// The legacy single-coin release, refused at a finish-only
				// rerun: fenced with its own code (see the offline docs).
				return nodepost.Candidate{}, nodepost.ErrLegacyRelease
			}
			return nodepost.Candidate{}, errAdvertState
		}
		result, err := nw.inner.CreateAction(ctx, args, "anvil")
		if err != nil || result == nil || result.SignableTransaction == nil {
			return nodepost.Candidate{}, errAdvertState
		}
		return nw.signAdvertReplacement(ctx, result.SignableTransaction, inputs)
	}, nil
}

func (nw *NodeWallet) advertReplacementInputs(ctx context.Context, wif string, original *transaction.Transaction, coins []*entity.Output) ([]sdk.CreateActionInput, []byte, map[transaction.Outpoint]advertReplacementInput, error) {
	key, err := ec.PrivateKeyFromWif(wif)
	if err != nil {
		return nil, nil, nil, errAdvertState
	}
	beef := transaction.NewBeef()
	inputs := make(map[transaction.Outpoint]advertReplacementInput, len(coins))
	args := make([]sdk.CreateActionInput, 0, len(coins))
	for i, coin := range coins {
		in := original.Inputs[i]
		outpoint := advertOutpoint(in)
		if coin.TxID == nil || outpoint.Txid.String() != *coin.TxID || outpoint.Index != coin.Vout || coin.Satoshis < 0 {
			return nil, nil, nil, errAdvertState
		}
		sign, size, err := nw.advertInputSigner(ctx, coin, key, len(coins) > 1)
		if err != nil {
			return nil, nil, nil, err
		}
		if beef.Transactions[outpoint.Txid] == nil {
			parent, err := nw.provider.GetBeefForTransaction(ctx, *coin.TxID, wdk.StorageGetBeefOptions{})
			if err != nil || parent == nil || beef.MergeBeef(parent) != nil {
				return nil, nil, nil, errAdvertState
			}
		}
		inputs[outpoint] = advertReplacementInput{coin: coin, sequence: in.SequenceNumber, sign: sign}
		args = append(args, sdk.CreateActionInput{Outpoint: outpoint, InputDescription: "Node advert funding", UnlockingScriptLength: size})
	}
	data, err := beef.Bytes()
	if err != nil {
		return nil, nil, nil, errAdvertState
	}
	return args, data, inputs, nil
}

func (nw *NodeWallet) advertInputSigner(ctx context.Context, coin *entity.Output, key *ec.PrivateKey, allowAdvert bool) (func(*transaction.Transaction, uint32) (*script.Script, error), uint32, error) {
	if coin.DerivationPrefix != nil && coin.DerivationSuffix != nil {
		var storedSender string
		if coin.SenderIdentityKey != nil {
			storedSender = *coin.SenderIdentityKey
		}
		sender, err := nw.advertChangeSender(ctx, storedSender)
		if err != nil {
			return nil, 0, errAdvertState
		}
		keyID := brc29.KeyID{DerivationPrefix: *coin.DerivationPrefix, DerivationSuffix: *coin.DerivationSuffix}
		lock, err := brc29.LockForSelf(sender, keyID, key)
		if err != nil || !bytes.Equal(*lock, coin.LockingScript) {
			return nil, 0, errAdvertState
		}
		unlocker, err := brc29.Unlock(sender, keyID, key)
		if err != nil {
			return nil, 0, errAdvertState
		}
		return unlocker.Sign, advertUnlockingLength, nil
	}
	if allowAdvert {
		decoded := pushdrop.Decode(script.NewFromBytes(coin.LockingScript))
		if decoded != nil && len(decoded.Fields) != 0 {
			protocol := overlay.Protocol(decoded.Fields[0])
			if unlocker := nodeaction.AdvertUnlocker(ctx, nw.inner, protocol); unlocker != nil {
				return func(tx *transaction.Transaction, i uint32) (*script.Script, error) {
					return unlocker.Sign(tx, int(i))
				}, unlocker.EstimateLength(), nil
			}
		}
	}
	return nil, 0, errAdvertState
}

func (nw *NodeWallet) signAdvertReplacement(ctx context.Context, signable *sdk.SignableTransaction, inputs map[transaction.Outpoint]advertReplacementInput) (nodepost.Candidate, error) {
	tx, err := transaction.NewTransactionFromBEEF(signable.Tx)
	if err != nil || len(tx.Inputs) != len(inputs) {
		return nodepost.Candidate{}, errAdvertState
	}
	funding := make([]string, len(tx.Inputs))
	ordered := make([]advertReplacementInput, len(tx.Inputs))
	seen := make(map[transaction.Outpoint]bool, len(tx.Inputs))
	for i, in := range tx.Inputs {
		outpoint := advertOutpoint(in)
		input, found := inputs[outpoint]
		if !found || seen[outpoint] {
			return nodepost.Candidate{}, errAdvertState
		}
		seen[outpoint] = true
		ordered[i] = input
		funding[i] = outpoint.String()
		source := in.SourceTxOutput()
		if source == nil || source.Satoshis != uint64(input.coin.Satoshis) || !bytes.Equal(*source.LockingScript, input.coin.LockingScript) {
			return nodepost.Candidate{}, errAdvertState
		}
		in.SequenceNumber = input.sequence
	}

	// Every sequence is part of the transaction before any input is signed.
	spends := make(map[uint32]sdk.SignActionSpend, len(ordered))
	for i, input := range ordered {
		unlocking, err := input.sign(tx, uint32(i))
		if err != nil {
			return nodepost.Candidate{}, errAdvertState
		}
		tx.Inputs[i].UnlockingScript = unlocking
		spends[uint32(i)] = sdk.SignActionSpend{UnlockingScript: *unlocking, SequenceNumber: &input.sequence}
	}
	if ok, err := storage.NewDefaultScriptsVerifier().VerifyScripts(ctx, tx); err != nil || !ok {
		return nodepost.Candidate{}, errAdvertState
	}
	signed, err := nw.inner.SignAction(ctx, sdk.SignActionArgs{
		Reference: signable.Reference, Spends: spends, Options: &sdk.SignActionOptions{NoSend: new(true)},
	}, "anvil")
	if err != nil || signed == nil || !tx.TxID().Equal(signed.Txid) {
		return nodepost.Candidate{}, errAdvertState
	}
	replacement := nodepost.Candidate{TxID: signed.Txid.String(), Signed: signed.Tx, Reference: string(signable.Reference), Funding: funding}
	replacement.Change, err = nw.SnapshotChange(ctx, replacement)
	action, coins, claimErr := nw.recoveryInputs(ctx, replacement)
	if err != nil || len(replacement.Change) == 0 || claimErr != nil || !nw.recoveryClaim(ctx, action.ID, coins) {
		return nodepost.Candidate{}, errAdvertState
	}
	return replacement, nil
}
