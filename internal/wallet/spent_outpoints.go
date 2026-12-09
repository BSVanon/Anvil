package wallet

import (
	"context"
	"errors"
	"fmt"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage/crud"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// rawTransactionReader reads the wallet's own transactions: the raw bytes of
// the ones it holds, keyed by txid, and the outpoints its unsigned actions
// hold reserved (an action created and not yet signed has no raw transaction).
// OutputStates and LiveSweeps are the scanner's spent check
// (scanner_spent_check.go).
type rawTransactionReader interface {
	RawTransactions(ctx context.Context, txids []string) (map[string][]byte, error)
	ReservedOutpoints(ctx context.Context) ([]transaction.Outpoint, error)
	OutputStates(ctx context.Context, txid string, vout uint32, limit int) ([]outputState, error)
	LiveSweeps(ctx context.Context, description string, limit int) ([]string, error)
}

// knownTxReader reads the toolbox storage's own tables: the known transaction
// table, where every action the wallet processed is kept, and the transaction
// and output tables, where an unsigned action's reserved inputs are marked
// spent by it (go-wallet-toolbox repo/transactions.go
// markReservedOutputsAsNotSpendable).
type knownTxReader struct {
	known   crud.KnownTx
	txs     crud.Transaction
	outputs crud.Output
}

func newKnownTxReader(known crud.KnownTx, txs crud.Transaction, outputs crud.Output) rawTransactionReader {
	return knownTxReader{known: known, txs: txs, outputs: outputs}
}

// RawTransactions reads one page of txids (the caller's page, at most
// basketPageSize, is the IN list).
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

// ReservedOutpoints returns the outpoints of the wallet-owned outputs that
// unsigned actions hold reserved, read in bounded pages (the same page size
// and page guard as EachOutput). An output row without a txid belongs to a
// transaction not yet processed, which no address listing can show; it is
// left out.
func (r knownTxReader) ReservedOutpoints(ctx context.Context) ([]transaction.Outpoint, error) {
	if r.txs == nil || r.outputs == nil {
		return nil, errors.New("no transaction tables")
	}
	var reserved []transaction.Outpoint
	for page := 0; page < maxBasketPages; page++ {
		rows, err := r.txs.Read().Status().Equals(wdk.TxStatusUnsigned).Paged(int(basketPageSize), page*int(basketPageSize), false).Find(ctx)
		if err != nil {
			return nil, fmt.Errorf("list unsigned actions: %w", err)
		}
		ids := make([]uint, 0, len(rows))
		for _, row := range rows {
			if row != nil {
				ids = append(ids, row.ID)
			}
		}
		if len(ids) > 0 {
			if reserved, err = r.spentBy(ctx, ids, reserved); err != nil {
				return nil, err
			}
		}
		if len(rows) < int(basketPageSize) {
			return reserved, nil
		}
	}
	return nil, errBasketTooLarge
}

// spentBy appends the outpoints of the outputs spent by the given transaction
// rows, in bounded pages.
func (r knownTxReader) spentBy(ctx context.Context, ids []uint, reserved []transaction.Outpoint) ([]transaction.Outpoint, error) {
	for page := 0; page < maxBasketPages; page++ {
		rows, err := r.outputs.Read().SpentBy().In(ids...).Paged(int(basketPageSize), page*int(basketPageSize), false).Find(ctx)
		if err != nil {
			return nil, fmt.Errorf("list reserved outputs: %w", err)
		}
		for _, row := range rows {
			if row == nil || row.TxID == nil {
				continue
			}
			txid, err := chainhash.NewHashFromHex(*row.TxID)
			if err != nil {
				return nil, fmt.Errorf("parse the reserved output's txid: %w", err)
			}
			reserved = append(reserved, transaction.Outpoint{Txid: *txid, Index: row.Vout})
		}
		if len(rows) < int(basketPageSize) {
			return reserved, nil
		}
	}
	return nil, errBasketTooLarge
}

// EachSpentOutpoint visits every outpoint spent as an input by a wallet action
// carrying any of labels whose transaction may not yet be visible on chain
// (every status but completed, which the toolbox sets once the transaction is
// proven). A completed spender is left out so the set does not grow with
// history; the scanner's per-coin spent check (scanner_spent_check.go) is
// what keeps a coin a completed sweep or withdrawal spent from being inserted
// again when a provider still lists it. Actions are read in bounded pages
// (the same page size and page guard as EachOutput); each page's raw
// transactions come from the wallet's own
// store, because the toolbox lists an action's inputs only when it holds them
// as its own outputs, which a swept identity coin never is. An unsigned action
// (status unsigned, or a zero txid: created, not yet signed, so without a raw
// transaction) is reserved, not an error: the wallet-owned outputs it reserved
// are visited from the wallet's output table, so a coin an unfinished
// withdrawal holds is never inserted again. A listed action in any other
// status whose raw transaction the store lacks is an error: the set would be
// incomplete.
func EachSpentOutpoint(ctx context.Context, w sdk.Interface, raw rawTransactionReader, labels []string, originator string, visit func(transaction.Outpoint) bool) error {
	if raw == nil {
		return errors.New("no raw transaction reader")
	}
	reserved := false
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
			switch {
			case action.Status == sdk.ActionStatusUnsigned || action.Txid == (chainhash.Hash{}):
				reserved = true
			case action.Status != sdk.ActionStatusCompleted:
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
			if reserved {
				return visitReserved(ctx, raw, visit)
			}
			return nil
		}
	}
	return errBasketTooLarge
}

func visitReserved(ctx context.Context, raw rawTransactionReader, visit func(transaction.Outpoint) bool) error {
	outpoints, err := raw.ReservedOutpoints(ctx)
	if err != nil {
		return fmt.Errorf("read the wallet's reserved outputs: %w", err)
	}
	for _, outpoint := range outpoints {
		if !visit(outpoint) {
			return nil
		}
	}
	return nil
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
