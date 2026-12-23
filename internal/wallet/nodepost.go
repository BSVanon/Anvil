package wallet

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/BSVanon/Anvil/internal/nodepost"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

var errAdvertState = errors.New("nodepost_wallet_state")

func (nw *NodeWallet) advertAction(ctx context.Context, c nodepost.Candidate) (*entity.Transaction, error) {
	rows, err := nw.provider.TransactionEntity().Read().TxID().Equals(c.TxID).
		Reference().Equals(c.Reference).IsOutgoing().Equals(true).Find(ctx)
	if err != nil || len(rows) != 1 {
		return nil, errAdvertState
	}
	return rows[0], nil
}

func (nw *NodeWallet) advertOutputs(ctx context.Context, id uint) ([]*entity.Output, error) {
	return nw.provider.OutputsEntity().Read().TransactionID().Equals(id).Find(ctx)
}

func (nw *NodeWallet) SnapshotChange(ctx context.Context, c nodepost.Candidate) ([]nodepost.Change, error) {
	nw.advertFunding.mu.Lock()
	defer nw.advertFunding.mu.Unlock()
	nw.advertFunding.generation.Add(1)
	action, err := nw.advertAction(ctx, c)
	if err != nil || action.Status != wdk.TxStatusNoSend {
		return nil, errAdvertState
	}
	known, err := nw.reconcileStore().KnownTxs(ctx, []string{c.TxID})
	if err != nil || known[c.TxID] == nil || known[c.TxID].Status != wdk.ProvenTxStatusNoSend {
		return nil, errAdvertState
	}
	return nw.readAdvertChange(ctx, action, c, false)
}

func (nw *NodeWallet) readAdvertChange(ctx context.Context, action *entity.Transaction, c nodepost.Candidate, mined bool) ([]nodepost.Change, error) {
	rows, err := nw.advertOutputs(ctx, action.ID)
	if err != nil {
		return nil, errAdvertState
	}
	tx, err := transaction.NewTransactionFromBEEF(c.Signed)
	if err != nil {
		return nil, errAdvertState
	}
	var result []nodepost.Change
	for _, row := range rows {
		if !row.Change {
			continue
		}
		if row.UserID != action.UserID || row.TxID == nil || *row.TxID != c.TxID || row.DerivationPrefix == nil || row.DerivationSuffix == nil ||
			row.BasketName == nil || *row.BasketName != wdk.BasketNameForChange ||
			!row.Spendable || row.SpentBy != nil || uint64(row.Vout) >= uint64(len(tx.Outputs)) {
			return nil, errAdvertState
		}
		output := tx.Outputs[row.Vout]
		if uint64(row.Satoshis) != output.Satoshis || !bytes.Equal(row.LockingScript, *output.LockingScript) {
			return nil, errAdvertState
		}
		if mined {
			index, err := nw.advertFundingIndex(ctx, row.ID)
			// The toolbox funder selects by user, basket, safety tier and reservation.
			if err != nil || len(index) != 1 || index[0].UserID != action.UserID || index[0].Status != wdk.UTXOStatusMined ||
				index[0].ReservedByID != nil || index[0].BasketName != wdk.BasketNameForChange ||
				index[0].Satoshis != output.Satoshis || index[0].EstimatedInputSize == 0 {
				return nil, errAdvertState
			}
		}
		change := nodepost.Change{Index: row.Vout, Prefix: *row.DerivationPrefix, Suffix: *row.DerivationSuffix,
			Description: row.Description}
		if row.SenderIdentityKey != nil {
			change.Sender = *row.SenderIdentityKey
		}
		if row.CustomInstructions != nil {
			change.Instructions = *row.CustomInstructions
		}
		result = append(result, change)
	}
	slices.SortFunc(result, func(a, b nodepost.Change) int { return int(a.Index) - int(b.Index) })
	return result, nil
}

func (nw *NodeWallet) MergeMined(ctx context.Context, c nodepost.Candidate, beef []byte, pin nodepost.ProofPin) error {
	action, err := nw.advertAction(ctx, c)
	if err != nil || len(c.Change) == 0 {
		return errAdvertState
	}
	if action.Status != wdk.TxStatusCompleted {
		if action.Status != wdk.TxStatusNoSend {
			return errAdvertState
		}
		args := sdk.InternalizeActionArgs{Tx: beef, Description: "Record mined node advert"}
		for _, change := range c.Change {
			prefix, pErr := base64.StdEncoding.DecodeString(change.Prefix)
			suffix, sErr := base64.StdEncoding.DecodeString(change.Suffix)
			sender, kErr := nw.advertChangeSender(ctx, change.Sender)
			if pErr != nil || sErr != nil || kErr != nil {
				return errAdvertState
			}
			args.Outputs = append(args.Outputs, sdk.InternalizeOutput{
				OutputIndex: change.Index, Protocol: sdk.InternalizeProtocolWalletPayment,
				PaymentRemittance: &sdk.Payment{DerivationPrefix: prefix, DerivationSuffix: suffix, SenderIdentityKey: sender},
			})
		}
		if err := checkedAdvertWrite(ctx, pin, func(ctx context.Context) error {
			res, err := nw.internalizingWallet().InternalizeAction(ctx, args, "anvil")
			if err != nil || res == nil || !res.Accepted {
				return errAdvertState
			}
			return nil
		}); err != nil {
			return err
		}
	}
	action, err = nw.advertAction(ctx, c)
	if err != nil || action.Status != wdk.TxStatusCompleted {
		return errAdvertState
	}
	known, err := nw.reconcileStore().KnownTxs(ctx, []string{c.TxID})
	if err != nil || known[c.TxID] == nil || known[c.TxID].Status != wdk.ProvenTxStatusCompleted {
		return errAdvertState
	}
	got, err := nw.readAdvertChange(ctx, action, c, true)
	if err != nil || !slices.Equal(got, c.Change) {
		return errAdvertState
	}
	missing := make(map[uint32]bool, len(c.Change))
	for _, change := range c.Change {
		missing[change.Index] = true
	}
	err = EachOutput(ctx, nw.inner, sdk.ListOutputsArgs{Basket: wdk.BasketNameForChange}, "anvil", func(o sdk.Output) bool {
		if o.Outpoint.Txid.String() == c.TxID && o.Spendable {
			delete(missing, o.Outpoint.Index)
		}
		return len(missing) != 0
	})
	if err != nil || len(missing) != 0 {
		return errAdvertState
	}
	return nil
}

func (nw *NodeWallet) RetireConflict(ctx context.Context, c nodepost.Candidate, competitor string, pin nodepost.ProofPin) error {
	action, err := nw.advertAction(ctx, c)
	if err != nil {
		return errAdvertState
	}
	store := nw.reconcileStore()
	if action.Status != wdk.TxStatusFailed {
		if action.Status != wdk.TxStatusNoSend {
			return errAdvertState
		}
		ev := wdk.BroadcastStatusEvent{TxID: c.TxID, Status: reconcileStatusDoubleSpend, CompetingTxs: []string{competitor}}
		var writeErr error
		cache, scopedStatus := nw.advertVerdictCache()
		if !applyAdvertConflict(ctx, cache, ev, scopedStatus, func(ctx context.Context, ev wdk.BroadcastStatusEvent) bool {
			writeErr = checkedAdvertWrite(ctx, pin, func(ctx context.Context) error {
				_, err := store.ProcessExternalTxStatusUpdate(ctx, ev)
				return err
			})
			return writeErr == nil
		}) {
			if errors.Is(writeErr, nodepost.ErrProofMoved) {
				return nodepost.ErrProofMoved
			}
			return errAdvertState
		}
	}
	action, err = nw.advertAction(ctx, c)
	if err != nil || action.Status != wdk.TxStatusFailed {
		return errAdvertState
	}
	known, err := store.KnownTxs(ctx, []string{c.TxID})
	if err != nil || known[c.TxID] == nil || known[c.TxID].Status != wdk.ProvenTxStatusDoubleSpend {
		return errAdvertState
	}
	for _, coin := range c.Funding {
		row, err := nw.advertCoin(ctx, action.UserID, coin)
		if err != nil || row.Spendable || row.SpentBy == nil {
			return errAdvertState
		}
		index, err := nw.advertFundingIndex(ctx, row.ID)
		if err != nil || len(index) != 0 {
			return errAdvertState
		}
	}
	return nil
}

func (nw *NodeWallet) advertCoin(ctx context.Context, user int, coin string) (*entity.Output, error) {
	id, index, ok := strings.Cut(coin, ".")
	if !ok {
		return nil, errAdvertState
	}
	rows, err := nw.provider.OutputsEntity().Read().TxID().Equals(id).UserID().Equals(user).Find(ctx)
	if err != nil {
		return nil, errAdvertState
	}
	for _, row := range rows {
		if strconv.FormatUint(uint64(row.Vout), 10) == index {
			return row, nil
		}
	}
	return nil, errAdvertState
}

func (nw *NodeWallet) advertFundingIndex(ctx context.Context, id uint) ([]*entity.UserUTXO, error) {
	return nw.provider.UserUTXOEntity().Read().OutputID().Equals(id).Find(ctx)
}

func (nw *NodeWallet) advertChangeSender(ctx context.Context, stored string) (*ec.PublicKey, error) {
	if stored != "" {
		return ec.PublicKeyFromString(stored)
	}
	identity, err := nw.inner.GetPublicKey(ctx, sdk.GetPublicKeyArgs{IdentityKey: true}, "anvil")
	if err != nil || identity == nil || identity.PublicKey == nil {
		return nil, errAdvertState
	}
	return identity.PublicKey, nil
}

func (nw *NodeWallet) advertVerdictCache() (*reconcileVerdictCache, bool) {
	if nw.reconcile != nil {
		if active := nw.reconcile.active.Load(); active != nil {
			return active.cache, false
		}
	}
	nw.advertVerdictsOnce.Do(func() { nw.advertVerdicts = newReconcileVerdictCache(1) })
	return nw.advertVerdicts, true
}
