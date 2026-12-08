package wallet

import (
	"context"
	"fmt"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// reconcileSweepEvery is the least time between two rebroadcasts for one
// funding-address coin.
const reconcileSweepEvery = 24 * time.Hour

// sweepDescription is the description the scanner gives the sweep of one
// funding-address coin (scanner_targets.go). The reconciler matches it to
// find a coin's sweeps.
func sweepDescription(txid string, vout uint32) string {
	if len(txid) > 16 {
		txid = txid[:16]
	}
	return fmt.Sprintf("Import P2PKH UTXO %s:%d", txid, vout)
}

// sweep handles a row 9 transaction (every input verified unspent, nobody
// sees it, no proof). One case is acted on: a sweep of a funding-address
// coin. For each such coin still unspent, exactly one of its pending sweeps,
// the oldest, is posted again through the wallet's idempotent broadcast path,
// at most once a day per coin. Nothing is created, signed or changed: the
// stored signed transaction is posted as it is. Every other row 9
// transaction is left alone. It reports whether a rebroadcast was sent.
func (c *reconcileCycle) sweep(ctx context.Context, it *reconcileItem) bool {
	description, coin, ok := sweepCoin(it)
	if !ok {
		return false
	}
	oldest, err := c.r.store.OldestSweep(ctx, description)
	if err != nil || oldest == nil || oldest.ID != it.row.ID {
		return false
	}
	key := reconcileSweepPrefix + coin
	value, found, err := c.r.store.GetKeyValue(ctx, key)
	if err != nil {
		return false
	}
	if found {
		// An unreadable time counts as long ago: a rebroadcast of a signed
		// transaction is harmless, and a bad value must not stop it for good.
		if last, err := time.Parse(time.RFC3339Nano, string(value)); err == nil && c.now.Sub(last) < reconcileSweepEvery {
			return false
		}
	}
	tx := sweepTransaction(it)
	if tx == nil {
		return false
	}
	// The time is written first, so a crash during the post cannot repeat it
	// within the day.
	if err := c.r.store.SetKeyValue(ctx, key, []byte(c.now.UTC().Format(time.RFC3339Nano))); err != nil {
		return false
	}
	result := c.r.services.postWalletNode(ctx, &walletBroadcastNode{txid: it.txid, tx: tx}, map[string]wdk.PostedTxID{})
	c.r.logger.DebugContext(ctx, "wallet reconcile rebroadcast a sweep", "txid", it.txid, "result", string(result.Result))
	return true
}

// sweepCoin reports whether T is a scanner sweep of one coin: it carries the
// sweep label, spends exactly one input, and its description names that
// input. It returns the description and the coin as "txid_vout".
func sweepCoin(it *reconcileItem) (string, string, bool) {
	if it.tx == nil || len(it.tx.Inputs) != 1 || !hasLabel(it.row.Labels, sweepLabel) {
		return "", "", false
	}
	input := it.tx.Inputs[0]
	if input.SourceTXID == nil {
		return "", "", false
	}
	description := sweepDescription(input.SourceTXID.String(), input.SourceTxOutIndex)
	if it.row.Description != description {
		return "", "", false
	}
	return description, reconcileOutpoint(input), true
}

// sweepTransaction rebuilds T's signed transaction with its source
// transaction attached, from the stored raw transaction and input BEEF, the
// same material the toolbox posts from. Nil when anything is missing.
func sweepTransaction(it *reconcileItem) *transaction.Transaction {
	if it.known == nil {
		return nil
	}
	inputBEEF := it.known.InputBEEF
	if len(inputBEEF) == 0 {
		inputBEEF = it.row.InputBEEF
	}
	if len(inputBEEF) == 0 || len(it.known.RawTx) == 0 {
		return nil
	}
	beef, err := transaction.NewBeefFromBytes(inputBEEF)
	if err != nil {
		return nil
	}
	if _, err := beef.MergeRawTx(it.known.RawTx, nil); err != nil {
		return nil
	}
	tx := beef.FindTransactionForSigning(it.txid)
	if tx == nil || !tx.TxID().Equal(*it.hash) {
		return nil
	}
	for _, input := range tx.Inputs {
		if input.SourceTransaction == nil {
			return nil
		}
	}
	return tx
}
