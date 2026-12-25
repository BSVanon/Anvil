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
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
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
	provider, err := storage.NewGORMProvider(walletNetwork(), services, append(opts, storage.WithLogger(logger))...)
	if err != nil {
		return nil, errAdvertState
	}
	w, err := toolbox.New(walletNetwork(), toolbox.WIF(wif), provider, toolbox.WithServices(services), toolbox.WithLogger(logger))
	if err != nil {
		provider.Stop(context.Background())
		return nil, errAdvertState
	}
	return &NodeWallet{inner: w, provider: provider, storage: provider, logger: logger}, nil
}

// PrepareAdvertReplacement constructs the operation used exclusively by the
// offline command. It copies the advert outputs and lets the wallet generate
// new change and calculate the fee for the same inputs.
func (nw *NodeWallet) PrepareAdvertReplacement(wif string) nodepost.PrepareReplacement {
	return func(ctx context.Context, c nodepost.Candidate, previous *nodepost.Candidate, resuming bool) (func(context.Context, func(*nodepost.Candidate) error) (nodepost.Candidate, error), error) {
		if nw.advertRecoveryServices == nil {
			return nil, errAdvertState
		}
		_, inputs, err := nw.recoveryInputs(ctx, c)
		if err != nil {
			return nil, err
		}
		if previous != nil {
			replacement, err := nw.advertAction(ctx, *previous)
			if err == nil && nw.recoveryClaim(ctx, replacement.ID, inputs) {
				change, err := nw.SnapshotChange(ctx, *previous)
				if err != nil || !slices.Equal(change, previous.Change) {
					return nil, errAdvertState
				}
				return func(context.Context, func(*nodepost.Candidate) error) (nodepost.Candidate, error) {
					return *previous, nil
				}, nil
			}
		}
		if claim := inputs[0].SpentBy; previous == nil && resuming && claim != nil && nw.recoveryClaim(ctx, *claim, inputs) {
			if saved, ok := nw.recoverParkedReplacement(ctx, c, *claim); ok {
				return func(_ context.Context, checkpoint func(*nodepost.Candidate) error) (nodepost.Candidate, error) {
					return saved, checkpoint(&saved)
				}, nil
			}
		}
		if _, err := nw.prepareAdvertReplacement(ctx, c, wif, resuming); err != nil {
			return nil, nw.recoveryFailure(ctx, c, resuming, err)
		}
		return func(ctx context.Context, checkpoint func(*nodepost.Candidate) error) (replacement nodepost.Candidate, err error) {
			// All claims and the signed wallet action commit with the release.
			// An interruption rolls back the release of every input.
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

func (nw *NodeWallet) recoveryInputs(ctx context.Context, c nodepost.Candidate) (*entity.Transaction, []*entity.Output, error) {
	action, err := nw.advertAction(ctx, c)
	if err != nil || len(c.Funding) == 0 {
		return nil, nil, errAdvertState
	}
	inputs := make([]*entity.Output, 0, len(c.Funding))
	for _, coin := range c.Funding {
		input, err := nw.advertCoin(ctx, action.UserID, coin)
		if err != nil {
			return nil, nil, errAdvertState
		}
		inputs = append(inputs, input)
	}
	return action, inputs, nil
}

func (nw *NodeWallet) recoveryClaim(ctx context.Context, owner uint, inputs []*entity.Output) bool {
	claimed, err := nw.provider.OutputsEntity().Read().SpentBy().Equals(owner).Find(ctx)
	if err != nil || len(claimed) != len(inputs) {
		return false
	}
	for _, input := range inputs {
		if input.Spendable || input.SpentBy == nil || *input.SpentBy != owner {
			return false
		}
		index, err := nw.advertFundingIndex(ctx, input.ID)
		if err != nil || len(index) != 0 {
			return false
		}
	}
	return true
}

// Clear the marker only after reading back the original's entire claim.
func (nw *NodeWallet) recoveryFailure(ctx context.Context, c nodepost.Candidate, resuming bool, cause error) error {
	if !resuming {
		return cause
	}
	if !nw.AdvertOriginalHolds(ctx, c) {
		return cause
	}
	return nodepost.ErrClaimRestored
}

// AdvertOriginalHolds reports whether the parked original action still claims
// every one of its inputs, and nothing else claims them or can fund with them.
func (nw *NodeWallet) AdvertOriginalHolds(ctx context.Context, c nodepost.Candidate) bool {
	action, inputs, err := nw.recoveryInputs(ctx, c)
	return err == nil && action.Status == wdk.TxStatusNoSend && nw.recoveryClaim(ctx, action.ID, inputs)
}

// An older marker may predate the signed checkpoint. Recover the wallet's
// exact parked bytes from the action holding the original inputs in that case.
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
	signed, err := signedAdvertBEEF(known[id].InputBEEF, known[id].RawTx, id)
	if err != nil {
		return nodepost.Candidate{}, false
	}
	a, err := transaction.NewTransactionFromBEEF(original.Signed)
	b, signedErr := transaction.NewTransactionFromBEEF(signed)
	if err != nil || signedErr != nil || a.Version != b.Version || a.LockTime != b.LockTime || len(a.Inputs) != len(b.Inputs) {
		return nodepost.Candidate{}, false
	}
	sequences := make(map[transaction.Outpoint]uint32, len(a.Inputs))
	for _, in := range a.Inputs {
		sequences[advertOutpoint(in)] = in.SequenceNumber
	}
	c := nodepost.Candidate{TxID: id, Reference: rows[0].Reference, Signed: signed}
	for _, in := range b.Inputs {
		outpoint := advertOutpoint(in)
		if sequence, ok := sequences[outpoint]; !ok || sequence != in.SequenceNumber {
			return nodepost.Candidate{}, false
		}
		delete(sequences, outpoint)
		c.Funding = append(c.Funding, outpoint.String())
	}
	c.Change, err = nw.SnapshotChange(ctx, c)
	if err != nil || len(c.Change) == 0 {
		return nodepost.Candidate{}, false
	}
	sameOutputs := slices.EqualFunc(advertPaymentOutputs(a, original.Change), advertPaymentOutputs(b, c.Change),
		func(a, b sdk.CreateActionOutput) bool {
			return a.Satoshis == b.Satoshis && bytes.Equal(a.LockingScript, b.LockingScript)
		})
	return c, sameOutputs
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
