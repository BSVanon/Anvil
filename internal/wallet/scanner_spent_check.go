package wallet

import (
	"context"
	"errors"
	"fmt"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// spentCheckRows is the most rows of one kind a spent check reads for one
// coin: output rows at its outpoint, or sweeps that name it. A full page
// without a decisive row is not a "no" (fail closed): the coin is not
// inserted this scan. In practice a coin has one output row at most, and a
// coin with any pending sweep is already in the known set, so only its
// completed sweeps reach this check.
const spentCheckRows = 8

var errSweepPending = errors.New("a sweep of this coin is not signed yet")

// outputState is the part of a wallet output row the spent check reads.
type outputState struct {
	spendable bool
	spent     bool // spent_by is set: a wallet transaction spends it
}

// walletSpent reports whether the wallet's own storage shows that it spent a
// listed coin, whatever an address provider lists: the known set holds a
// coin's spenders only while they are pending, so a coin spent by a
// completed sweep or withdrawal is caught here. Only local evidence is used;
// a provider that lags on its listing can lag on its spent answers too.
//
//   - An output row of the wallet at the outpoint that a wallet transaction
//     spends, or that is not spendable, means the wallet spent the coin (a
//     withdrawal among others) or holds it as unusable. The scanner then never
//     internalizes over that row, which would reset its spent_by and
//     spendable flags. A spendable, unspent row is left to the known set, as
//     before: in a pot it is already known; out of every basket (let go, or
//     a payment the wallet made to its own address) it is a candidate.
//   - A coin the wallet never held as an output is spent by a sweep (the only
//     node action whose input is an outside coin). Its sweeps are found by
//     their exact description (sweepDescription, unchanged since the first
//     sweeps) among actions labelled sweepLabel whose status is neither
//     failed nor aborted, newest first; one counts only when its raw
//     transaction, read from the wallet's store, spends the outpoint (the
//     description names the txid cut to 16 digits).
//
// Bound: per listed coin not in the known set, one output-row read of at most
// spentCheckRows rows, one sweep query of at most spentCheckRows rows, and one
// read of at most spentCheckRows stored transactions; nothing grows with
// history. Any fault, a live sweep not yet signed, or a full page without a
// decisive row is an error: the coin is not inserted this scan and is
// checked again next scan.
func (s *Scanner) walletSpent(ctx context.Context, utxo wocUTXO) (bool, error) {
	if s.rawTxs == nil {
		return false, errors.New("no wallet storage reader")
	}
	rows, err := s.rawTxs.OutputStates(ctx, utxo.TxHash, utxo.TxPos, spentCheckRows)
	if err != nil {
		return false, fmt.Errorf("read the wallet's outputs: %w", err)
	}
	for _, row := range rows {
		if row.spent || !row.spendable {
			return true, nil
		}
	}
	if len(rows) >= spentCheckRows {
		return false, fmt.Errorf("%d or more output rows share this outpoint", spentCheckRows)
	}
	sweeps, err := s.rawTxs.LiveSweeps(ctx, sweepDescription(utxo.TxHash, utxo.TxPos), spentCheckRows)
	if err != nil {
		return false, fmt.Errorf("read the wallet's sweeps: %w", err)
	}
	if len(sweeps) == 0 {
		return false, nil
	}
	for _, txid := range sweeps {
		if txid == "" || txid == zeroTxID {
			return false, errSweepPending
		}
	}
	raw, err := s.rawTxs.RawTransactions(ctx, sweeps)
	if err != nil {
		return false, fmt.Errorf("read the wallet's sweeps: %w", err)
	}
	for _, txid := range sweeps {
		bytes, ok := raw[txid]
		if !ok {
			return false, fmt.Errorf("the wallet holds no transaction %s", txid)
		}
		tx, err := transaction.NewTransactionFromBytes(bytes)
		if err != nil {
			return false, fmt.Errorf("parse the wallet's transaction %s: %w", txid, err)
		}
		for _, input := range tx.Inputs {
			if input.SourceTXID != nil && input.SourceTXID.String() == utxo.TxHash && input.SourceTxOutIndex == utxo.TxPos {
				return true, nil
			}
		}
	}
	if len(sweeps) >= spentCheckRows {
		return false, fmt.Errorf("%d or more sweeps share this coin's description and none read spends it", spentCheckRows)
	}
	return false, nil
}

// spentCheckFailed is the scan outcome of a coin whose spent check failed.
func spentCheckFailed(detail ScanDetail, sweepPending bool) ScanDetail {
	detail.Status, detail.Error = "error", scanWalletReadFailed
	if sweepPending {
		detail.Error = scanSweepPending
	}
	return detail
}

// OutputStates reads at most limit of the wallet's output rows at the
// outpoint, in any state. The txid is matched on the output's transaction
// row (an indexed column).
func (r knownTxReader) OutputStates(ctx context.Context, txid string, vout uint32, limit int) ([]outputState, error) {
	if r.outputs == nil {
		return nil, errors.New("no output table")
	}
	rows, err := r.outputs.Read().TxID().Equals(txid).Vout().Equals(vout).Paged(limit, 0, false).Find(ctx)
	if err != nil {
		return nil, err
	}
	states := make([]outputState, 0, len(rows))
	for _, row := range rows {
		if row != nil {
			states = append(states, outputState{spendable: row.Spendable, spent: row.SpentBy != nil})
		}
	}
	return states, nil
}

// LiveSweeps lists, newest first, at most limit sweeps with this exact
// description whose status is neither failed nor aborted (the query the
// reconciler's OldestSweep makes, with completed included). A sweep not yet
// signed has no txid and is listed as "".
func (r knownTxReader) LiveSweeps(ctx context.Context, description string, limit int) ([]string, error) {
	if r.txs == nil {
		return nil, errors.New("no transaction table")
	}
	rows, err := r.txs.Read().Labels().ContainAny(sweepLabel).DescriptionContains().Equals(description).
		Status().NotIn(wdk.TxStatusFailed, wdk.TxStatusAborted).Paged(limit, 0, true).Find(ctx)
	if err != nil {
		return nil, err
	}
	txids := make([]string, 0, len(rows))
	for _, row := range rows {
		if row == nil {
			continue
		}
		txid := ""
		if row.TxID != nil {
			txid = *row.TxID
		}
		txids = append(txids, txid)
	}
	return txids, nil
}
