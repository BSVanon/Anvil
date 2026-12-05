package wallet

import (
	"context"
	"errors"
	"fmt"

	"github.com/bsv-blockchain/go-sdk/transaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage/crud"
)

// rawTransactionReader returns the raw bytes of the wallet's own transactions,
// keyed by txid, for the txids it holds.
type rawTransactionReader interface {
	RawTransactions(ctx context.Context, txids []string) (map[string][]byte, error)
}

// knownTxReader reads raw transactions from the toolbox storage's known
// transaction table, where every action the wallet created is kept.
type knownTxReader struct{ known crud.KnownTx }

func newKnownTxReader(known crud.KnownTx) rawTransactionReader { return knownTxReader{known: known} }

func (r knownTxReader) RawTransactions(ctx context.Context, txids []string) (map[string][]byte, error) {
	if r.known == nil {
		return nil, errors.New("no known transaction table")
	}
	rows, err := r.known.Read().TxIDs(txids...).Find(ctx)
	if err != nil {
		return nil, err
	}
	raw := make(map[string][]byte, len(rows))
	for _, row := range rows {
		if row != nil && len(row.RawTx) > 0 {
			raw[row.TxID] = row.RawTx
		}
	}
	return raw, nil
}

// EachSpentOutpoint visits every outpoint spent as an input by a wallet action
// carrying any of labels whose transaction may not yet be visible on chain
// (every status but completed, which the toolbox sets once the transaction is
// proven). Actions are read in bounded pages (the same page size and page guard
// as EachOutput); each page's raw transactions come from the wallet's own
// store, because the toolbox lists an action's inputs only when it holds them
// as its own outputs, which a swept identity coin never is. A listed action
// whose raw transaction the store lacks is an error: the set would be
// incomplete.
func EachSpentOutpoint(ctx context.Context, w sdk.Interface, raw rawTransactionReader, labels []string, originator string, visit func(transaction.Outpoint) bool) error {
	if raw == nil {
		return errors.New("no raw transaction reader")
	}
	var offset uint32
	for page := 0; page < maxBasketPages; page++ {
		limit, start := basketPageSize, offset
		listed, err := w.ListActions(ctx, sdk.ListActionsArgs{
			Labels: labels, LabelQueryMode: sdk.QueryModeAny, Limit: &limit, Offset: &start,
		}, originator)
		if err != nil {
			return err
		}
		if listed == nil {
			return errors.New("the wallet returned no action list")
		}
		var pending []string
		for _, action := range listed.Actions {
			if action.Status != sdk.ActionStatusCompleted {
				pending = append(pending, action.Txid.String())
			}
		}
		if len(pending) > 0 {
			more, err := visitInputs(ctx, raw, pending, visit)
			if err != nil || !more {
				return err
			}
		}
		offset += uint32(len(listed.Actions))
		if uint32(len(listed.Actions)) < limit || offset >= listed.TotalActions {
			return nil
		}
	}
	return errBasketTooLarge
}

func visitInputs(ctx context.Context, raw rawTransactionReader, txids []string, visit func(transaction.Outpoint) bool) (bool, error) {
	rawTxs, err := raw.RawTransactions(ctx, txids)
	if err != nil {
		return false, fmt.Errorf("read the wallet's transactions: %w", err)
	}
	for _, txid := range txids {
		bytes, ok := rawTxs[txid]
		if !ok {
			return false, fmt.Errorf("the wallet holds no transaction %s", txid)
		}
		tx, err := transaction.NewTransactionFromBytes(bytes)
		if err != nil {
			return false, fmt.Errorf("parse the wallet's transaction %s: %w", txid, err)
		}
		for _, input := range tx.Inputs {
			if input.SourceTXID == nil {
				continue
			}
			if !visit(transaction.Outpoint{Txid: *input.SourceTXID, Index: input.SourceTxOutIndex}) {
				return false, nil
			}
		}
	}
	return true, nil
}
