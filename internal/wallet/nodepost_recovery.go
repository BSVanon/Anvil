package wallet

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"slices"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/brc29"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/defs"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage"
	toolbox "github.com/bsv-blockchain/go-wallet-toolbox/pkg/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
	"gorm.io/gorm"
)

// OpenAdvertRecovery opens an existing wallet without the daemon's scan,
// migration, unsigned cleanup, or waiting-transaction retry.
func OpenAdvertRecovery(wif, dataDir string, chain *headers.Store, logger *slog.Logger) (*NodeWallet, error) {
	services := NewAnvilServices(chain, nil, nil, logger)
	return openAdvertRecovery(wif, dataDir, services, logger)
}

func openAdvertRecovery(wif, dataDir string, services wdk.Services, logger *slog.Logger) (*NodeWallet, error) {
	path := filepath.Join(dataDir, "wallet.db")
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		return nil, errAdvertState
	}
	nw, err := newAdvertRecoveryWallet(wif, services, logger, walletStorageOptions(path, services))
	if err != nil {
		return nil, err
	}
	nw.advertRecoveryServices = services
	return nw, nil
}

func newAdvertRecoveryWallet(wif string, services wdk.Services, logger *slog.Logger, opts []storage.ProviderOption) (*NodeWallet, error) {
	if wif == "" {
		return nil, errAdvertState
	}
	provider, err := storage.NewGORMProvider(defs.NetworkMainnet, services, append(opts, storage.WithLogger(logger))...)
	if err != nil {
		return nil, errAdvertState
	}
	w, err := toolbox.New(defs.NetworkMainnet, toolbox.WIF(wif), provider, toolbox.WithServices(services), toolbox.WithLogger(logger))
	if err != nil {
		provider.Stop(context.Background())
		return nil, errAdvertState
	}
	return &NodeWallet{inner: w, provider: provider, storage: provider, logger: logger}, nil
}

// PrepareAdvertReplacement constructs the operation used exclusively by the
// offline command. It copies the advert outputs and lets the wallet generate
// new change and calculate the fee for the same input.
func (nw *NodeWallet) PrepareAdvertReplacement(wif string) nodepost.PrepareReplacement {
	return func(ctx context.Context, c nodepost.Candidate, previous *nodepost.Candidate, resuming bool) (func(context.Context, func(*nodepost.Candidate) error) (nodepost.Candidate, error), error) {
		if nw.advertRecoveryServices == nil {
			return nil, errAdvertState
		}
		input, err := nw.recoveryInput(ctx, c)
		if err != nil {
			return nil, err
		}
		if previous != nil && input.SpentBy != nil {
			replacement, err := nw.advertAction(ctx, *previous)
			if err == nil && *input.SpentBy == replacement.ID && !input.Spendable {
				change, err := nw.SnapshotChange(ctx, *previous)
				if err != nil || !slices.Equal(change, previous.Change) {
					return nil, errAdvertState
				}
				return func(context.Context, func(*nodepost.Candidate) error) (nodepost.Candidate, error) {
					return *previous, nil
				}, nil
			}
		}
		if previous == nil && resuming && input.SpentBy != nil {
			if saved, ok := nw.recoverParkedReplacement(ctx, c, *input.SpentBy); ok {
				return func(_ context.Context, checkpoint func(*nodepost.Candidate) error) (nodepost.Candidate, error) {
					return saved, checkpoint(&saved)
				}, nil
			}
		}
		if _, err := nw.prepareAdvertReplacement(ctx, c, wif, resuming); err != nil {
			return nil, nw.recoveryFailure(ctx, c, resuming, err)
		}
		return func(ctx context.Context, checkpoint func(*nodepost.Candidate) error) (replacement nodepost.Candidate, err error) {
			// The explicit funding claim and signed wallet action commit with
			// the release. An interruption rolls back the free coin as well.
			err = nw.provider.Database.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
				services := nw.advertRecoveryServices
				local, err := newAdvertRecoveryWallet(wif, services, nw.logger, []storage.ProviderOption{
					storage.WithGORM(tx), storage.WithBeefVerifier(storage.NewDefaultBeefVerifier(services)),
				})
				if err != nil {
					return err
				}
				defer local.Close()
				build, err := local.prepareAdvertReplacement(ctx, c, wif, resuming)
				if err != nil {
					return err
				}
				replacement, err = build(ctx, checkpoint)
				if err != nil {
					return err
				}
				return checkpoint(&replacement)
			})
			if err != nil {
				err = nw.recoveryFailure(ctx, c, resuming, err)
			}
			return replacement, err
		}, nil
	}
}

func (nw *NodeWallet) recoveryInput(ctx context.Context, c nodepost.Candidate) (*entity.Output, error) {
	if len(c.Funding) != 1 {
		return nil, errAdvertState
	}
	action, err := nw.advertAction(ctx, c)
	if err != nil {
		return nil, err
	}
	return nw.advertCoin(ctx, action.UserID, c.Funding[0])
}

// recoveryFailure permits clearing the marker only after reading back the
// original's exclusive claim. A rolled-back replacement leaves that claim intact.
func (nw *NodeWallet) recoveryFailure(ctx context.Context, c nodepost.Candidate, resuming bool, cause error) error {
	if !resuming {
		return cause
	}
	action, err := nw.advertAction(ctx, c)
	if err != nil || action.Status != wdk.TxStatusNoSend {
		return cause
	}
	input, err := nw.advertCoin(ctx, action.UserID, c.Funding[0])
	if err != nil || input.Spendable || input.SpentBy == nil || *input.SpentBy != action.ID {
		return cause
	}
	rows, err := nw.advertFundingIndex(ctx, input.ID)
	if err != nil || len(rows) != 0 {
		return cause
	}
	return nodepost.ErrClaimRestored
}

// An older marker may predate the signed checkpoint. Recover the wallet's
// exact parked bytes from the action holding the original input in that case.
func (nw *NodeWallet) recoverParkedReplacement(ctx context.Context, original nodepost.Candidate, claim uint) (nodepost.Candidate, bool) {
	action, err := nw.advertAction(ctx, original)
	if err != nil || claim == action.ID {
		return nodepost.Candidate{}, false
	}
	rows, err := nw.provider.TransactionEntity().Read().ID(claim).Find(ctx)
	if err != nil || len(rows) != 1 || rows[0].TxID == nil || rows[0].UserID != action.UserID ||
		!rows[0].IsOutgoing || rows[0].Status != wdk.TxStatusNoSend {
		return nodepost.Candidate{}, false
	}
	id := *rows[0].TxID
	known, err := nw.reconcileStore().KnownTxs(ctx, []string{id})
	if err != nil || known[id] == nil || known[id].Status != wdk.ProvenTxStatusNoSend {
		return nodepost.Candidate{}, false
	}
	beef, err := transaction.NewBeefFromBytes(known[id].InputBEEF)
	if err != nil {
		return nodepost.Candidate{}, false
	}
	entry, err := beef.MergeRawTx(known[id].RawTx, nil)
	if err != nil || entry.Transaction.TxID().String() != id {
		return nodepost.Candidate{}, false
	}
	signed, err := beef.AtomicBytes(entry.Transaction.TxID())
	if err != nil {
		return nodepost.Candidate{}, false
	}
	c := nodepost.Candidate{TxID: id, Reference: rows[0].Reference, Signed: signed, Funding: original.Funding}
	c.Change, err = nw.SnapshotChange(ctx, c)
	if err != nil || len(c.Change) == 0 {
		return nodepost.Candidate{}, false
	}
	a, err := transaction.NewTransactionFromBEEF(original.Signed)
	b := entry.Transaction
	if err != nil || a.Version != b.Version || a.LockTime != b.LockTime || len(b.Inputs) != 1 ||
		a.Inputs[0].SequenceNumber != b.Inputs[0].SequenceNumber {
		return nodepost.Candidate{}, false
	}
	sameOutputs := slices.EqualFunc(advertPaymentOutputs(a, original.Change), advertPaymentOutputs(b, c.Change),
		func(a, b sdk.CreateActionOutput) bool {
			return a.Satoshis == b.Satoshis && bytes.Equal(a.LockingScript, b.LockingScript)
		})
	return c, sameOutputs
}

func (nw *NodeWallet) prepareAdvertReplacement(ctx context.Context, c nodepost.Candidate, wif string, resuming bool) (func(context.Context, func(*nodepost.Candidate) error) (nodepost.Candidate, error), error) {
	if len(c.Funding) != 1 || len(c.Change) == 0 {
		return nil, errAdvertState
	}
	change, err := nw.SnapshotChange(ctx, c)
	if err != nil || !slices.Equal(change, c.Change) {
		return nil, errAdvertState
	}
	action, err := nw.advertAction(ctx, c)
	if err != nil {
		return nil, errAdvertState
	}
	input, err := nw.advertCoin(ctx, action.UserID, c.Funding[0])
	if err != nil || (!resuming && input.SpentBy == nil) || input.Spendable != (input.SpentBy == nil) || (input.SpentBy != nil && *input.SpentBy != action.ID) ||
		input.DerivationPrefix == nil || input.DerivationSuffix == nil || input.TxID == nil {
		return nil, errAdvertState
	}
	claimed, err := nw.provider.OutputsEntity().Read().SpentBy().Equals(action.ID).Find(ctx)
	if err != nil || (input.SpentBy != nil && (len(claimed) != 1 || claimed[0].ID != input.ID)) ||
		(input.SpentBy == nil && len(claimed) != 0) {
		return nil, errAdvertState
	}
	key, kErr := ec.PrivateKeyFromWif(wif)
	var storedSender string
	if input.SenderIdentityKey != nil {
		storedSender = *input.SenderIdentityKey
	}
	sender, sErr := nw.advertChangeSender(ctx, storedSender)
	if kErr != nil || sErr != nil {
		return nil, errAdvertState
	}
	keyID := brc29.KeyID{DerivationPrefix: *input.DerivationPrefix, DerivationSuffix: *input.DerivationSuffix}
	unlock, err := brc29.Unlock(sender, keyID, key)
	if err != nil {
		return nil, errAdvertState
	}
	lock, err := brc29.LockForSelf(sender, keyID, key)
	if err != nil || !slices.Equal(*lock, input.LockingScript) {
		return nil, errAdvertState
	}
	beef, err := nw.provider.GetBeefForTransaction(ctx, *input.TxID, wdk.StorageGetBeefOptions{})
	if err != nil {
		return nil, errAdvertState
	}
	fundingBEEF, err := beef.Bytes()
	if err != nil {
		return nil, errAdvertState
	}
	original, err := transaction.NewTransactionFromBEEF(c.Signed)
	if err != nil {
		return nil, errAdvertState
	}
	id, err := chainhash.NewHashFromHex(*input.TxID)
	if err != nil {
		return nil, errAdvertState
	}
	outpoint := transaction.Outpoint{Txid: *id, Index: input.Vout}
	noSend, sign := true, false
	args := sdk.CreateActionArgs{
		Description: action.Description, InputBEEF: fundingBEEF,
		Version: &original.Version, LockTime: &original.LockTime,
		Inputs:  []sdk.CreateActionInput{{Outpoint: outpoint, InputDescription: "Node advert funding", UnlockingScriptLength: 108}},
		Options: &sdk.CreateActionOptions{NoSend: &noSend, SignAndProcess: &sign, RandomizeOutputs: &sign},
	}
	args.Outputs = advertPaymentOutputs(original, change)
	if len(args.Outputs) == 0 {
		return nil, errAdvertState
	}
	return func(ctx context.Context, checkpoint func(*nodepost.Candidate) error) (nodepost.Candidate, error) {
		if input.SpentBy != nil {
			if err := nw.provider.Database.CreateRepositories().Outputs.RecreateSpentOutputs(ctx, action.ID); err != nil {
				return nodepost.Candidate{}, errAdvertState
			}
		}
		if err := checkpoint(nil); err != nil {
			return nodepost.Candidate{}, errAdvertState
		}
		result, err := nw.inner.CreateAction(ctx, args, "anvil")
		if err != nil || result == nil || result.SignableTransaction == nil {
			return nodepost.Candidate{}, errAdvertState
		}
		signable := result.SignableTransaction
		tx, err := transaction.NewTransactionFromBEEF(signable.Tx)
		if err != nil || len(tx.Inputs) != 1 || !tx.Inputs[0].SourceTXID.Equal(*id) || tx.Inputs[0].SourceTxOutIndex != input.Vout {
			return nodepost.Candidate{}, errAdvertState
		}
		sequence := original.Inputs[0].SequenceNumber
		tx.Inputs[0].SequenceNumber = sequence
		tx.Inputs[0].SetSourceTxOutput(&transaction.TransactionOutput{
			Satoshis: uint64(input.Satoshis), LockingScript: script.NewFromBytes(input.LockingScript),
		})
		unlocking, err := unlock.Sign(tx, 0)
		if err != nil {
			return nodepost.Candidate{}, errAdvertState
		}
		signed, err := nw.inner.SignAction(ctx, sdk.SignActionArgs{
			Reference: signable.Reference,
			Spends:    map[uint32]sdk.SignActionSpend{0: {UnlockingScript: *unlocking, SequenceNumber: &sequence}},
			Options:   &sdk.SignActionOptions{NoSend: &noSend},
		}, "anvil")
		if err != nil || signed == nil {
			return nodepost.Candidate{}, errAdvertState
		}
		replacement := nodepost.Candidate{TxID: signed.Txid.String(), Signed: signed.Tx, Reference: string(signable.Reference), Funding: c.Funding}
		replacement.Change, err = nw.SnapshotChange(ctx, replacement)
		if err != nil || len(replacement.Change) == 0 {
			return nodepost.Candidate{}, errAdvertState
		}
		return replacement, nil
	}, nil
}

func advertPaymentOutputs(tx *transaction.Transaction, change []nodepost.Change) []sdk.CreateActionOutput {
	var outputs []sdk.CreateActionOutput
	for i, output := range tx.Outputs {
		if !slices.ContainsFunc(change, func(c nodepost.Change) bool { return c.Index == uint32(i) }) {
			outputs = append(outputs, sdk.CreateActionOutput{
				LockingScript: *output.LockingScript, Satoshis: output.Satoshis, OutputDescription: "Node advert",
			})
		}
	}
	return outputs
}
