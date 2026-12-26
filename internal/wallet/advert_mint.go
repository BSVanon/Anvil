package wallet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/BSVanon/Anvil/internal/nodepost"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	feemodel "github.com/bsv-blockchain/go-sdk/transaction/fee_model"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/brc29"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/defs"
)

var ErrAdvertFunding = errors.New("advert_no_verified_funding")
var ErrAdvertFundingUnconfirmed = fmt.Errorf("advert_funding_unconfirmed: %w", ErrAdvertFunding)

// BuildAdvertMint chooses a wallet-owned coin that the caller verified against
// the node's current chain view and provider walk, and signs only that input.
// verify returns a coin's checked BEEF, or nil; its error means the refusal
// applies to every coin, so the selection stops there.
func (nw *NodeWallet) BuildAdvertMint(ctx context.Context, key *ec.PrivateKey, args sdk.CreateActionArgs,
	verify func(context.Context, string) ([]byte, error), keep func([]byte, string) error,
) (nodepost.Candidate, error) {
	const pageSize = 100
	minimum, err := advertMintMinimum(args.Outputs)
	if err != nil {
		return nodepost.Candidate{}, err
	}
	held, err := nw.heldAdvertTransactions(ctx)
	if err != nil {
		return nodepost.Candidate{}, ErrAdvertFunding
	}
	fundingErr := ErrAdvertFunding
	store := providerDefaultOutputStore{provider: nw.provider, identityKey: fmt.Sprintf("%x", key.PubKey().Compressed())}
	for offset := 0; ; offset += pageSize {
		rows, err := store.SpendableDefaultPage(ctx, offset, pageSize)
		if err != nil {
			return nodepost.Candidate{}, ErrAdvertFunding
		}
		ids := make([]uint, 0, len(rows))
		for _, row := range rows {
			ids = append(ids, row.ID)
		}
		funding, err := store.UserUTXOs(ctx, ids)
		if err != nil {
			return nodepost.Candidate{}, ErrAdvertFunding
		}
		for _, row := range rows {
			index := funding[row.ID]
			if index == nil || index.ReservedByID != nil || index.UserID != row.UserID ||
				row.SpentBy != nil || row.TxID == nil || held[*row.TxID] || row.Satoshis <= 0 || uint64(row.Satoshis) < minimum ||
				row.DerivationPrefix == nil || row.DerivationSuffix == nil {
				continue
			}
			coin := fmt.Sprintf("%s.%d", *row.TxID, row.Vout)
			beef, everyCoin := verify(ctx, coin)
			if len(beef) == 0 && nw.isUnconfirmedCredit(ctx, *row.TxID) {
				fundingErr = ErrAdvertFundingUnconfirmed
			}
			if everyCoin != nil {
				return nodepost.Candidate{}, fundingErr
			}
			tx, err := transaction.NewTransactionFromBEEF(beef)
			if err != nil || tx.TxID().String() != *row.TxID || uint64(row.Vout) >= uint64(len(tx.Outputs)) {
				continue
			}
			source := tx.Outputs[row.Vout]
			if source.Satoshis != uint64(row.Satoshis) || !bytes.Equal(*source.LockingScript, row.LockingScript) {
				continue
			}
			var storedSender string
			if row.SenderIdentityKey != nil {
				storedSender = *row.SenderIdentityKey
			}
			sender, err := nw.advertChangeSender(ctx, storedSender)
			if err != nil {
				continue
			}
			keyID := brc29.KeyID{DerivationPrefix: *row.DerivationPrefix, DerivationSuffix: *row.DerivationSuffix}
			lock, err := brc29.LockForSelf(sender, keyID, key)
			if err != nil || !bytes.Equal(*lock, *source.LockingScript) {
				continue
			}
			signer, err := brc29.Unlock(sender, keyID, key)
			if err != nil {
				continue
			}
			outpoint := transaction.Outpoint{Txid: *tx.TxID(), Index: row.Vout}
			args.InputBEEF, args.Inputs = beef, []sdk.CreateActionInput{{
				Outpoint: outpoint, InputDescription: "Node advert funding", UnlockingScriptLength: advertUnlockingLength,
			}}
			candidate, err := signExplicitAdvert(ctx, nw.inner, args, &transaction.TransactionOutput{
				Satoshis: source.Satoshis, LockingScript: script.NewFromBytes(row.LockingScript),
			}, signer, nil, func(reference []byte) error { return keep(reference, coin) })
			if candidate.Reference != "" || !errors.Is(err, ErrAdvertFunding) {
				return candidate, err
			}
		}
		if len(rows) < pageSize || ctx.Err() != nil {
			return nodepost.Candidate{}, fundingErr
		}
	}
}

// The poster requires wallet change. Model the explicit P2PKH input and
// one P2PKH change output at the wallet provider's default fee rate.
func advertMintMinimum(outputs []sdk.CreateActionOutput) (uint64, error) {
	feeModel := feemodel.SatoshisPerKilobyte{Satoshis: uint64(defs.DefaultFeeModel().Value)}
	tx := transaction.NewTransaction()
	tx.AddInput(&transaction.TransactionInput{UnlockingScript: script.NewFromBytes(make([]byte, advertUnlockingLength))})
	tx.AddOutput(&transaction.TransactionOutput{LockingScript: script.NewFromBytes(make([]byte, 25))})
	changeSpendFee, err := feeModel.ComputeFee(tx)
	if err != nil {
		return 0, ErrAdvertFunding
	}
	// The toolbox's change floor is twice the fee for a minimal P2PKH spend.
	minimum := 2 * changeSpendFee
	for _, output := range outputs {
		if output.Satoshis > math.MaxUint64-minimum {
			return 0, ErrAdvertFunding
		}
		minimum += output.Satoshis
		tx.AddOutput(&transaction.TransactionOutput{LockingScript: script.NewFromBytes(output.LockingScript)})
	}
	fee, err := feeModel.ComputeFee(tx)
	if err != nil || fee > math.MaxUint64-minimum {
		return 0, ErrAdvertFunding
	}
	return minimum + fee, nil
}
