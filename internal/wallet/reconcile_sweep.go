package wallet

import (
	"context"
	"fmt"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// reconcileSweepEvery is the least time between two re-posts for one
// funding-address coin.
const reconcileSweepEvery = 24 * time.Hour

// sweepDescription is the description the scanner gives the sweep of one
// funding-address coin (scanner_targets.go): the coin's txid cut to 16 hex
// digits. The reconciler matches it to find a coin's sweeps; its own day
// key names the coin by its full txid.
func sweepDescription(txid string, vout uint32) string {
	if len(txid) > 16 {
		txid = txid[:16]
	}
	return fmt.Sprintf("Import P2PKH UTXO %s:%d", txid, vout)
}

// sweep handles a row 9 transaction (every input verified unspent, nobody
// sees it, no proof). One case is acted on: a sweep of a funding-address
// coin. For each such coin still unspent, exactly one of its pending sweeps,
// the oldest, is posted again, at most once a day per coin. Nothing is
// created, signed or changed: the stored signed transaction is posted as it
// is. Every other row 9 transaction is left alone.
//
// Right before the post the coin is checked again, past every cache, and
// must still be unspent; and the post is skipped while the wallet holds a
// newer sweep of the same coin that is still in flight: younger than the
// minimum age, whatever its status. An older newer sweep, pending or not,
// does not hold it back: stale pending sweeps of one coin are what the
// re-post is for. The post walks the broadcaster for real, even when this process
// already recorded the transaction as accepted. It reports whether a walk
// was made and answered, accepted or refused; only then is the day's time
// written (a crash between the walk and the write repeats a harmless
// re-post). An ambiguous answer holds the coin back like a lookup fault.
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
		// An unreadable time counts as long ago: a re-post of a signed
		// transaction is harmless, and a bad value must not stop it for good.
		if last, err := time.Parse(time.RFC3339Nano, string(value)); err == nil && c.now.Sub(last) < reconcileSweepEvery {
			return false
		}
	}
	holdKey := "repost:" + coin
	if c.r.backoff.held(holdKey) {
		return false
	}
	newer, err := c.r.store.NewerSweep(ctx, description, it.row.ID, c.now.Add(-c.r.cfg.MinAge))
	if err != nil || newer {
		return false
	}
	tx := sweepTransaction(it)
	if tx == nil || !c.ev.freshUnspent(ctx, coin) {
		return false
	}
	result, walked := c.r.services.repostWalletTx(ctx, it.txid, tx)
	if !walked {
		return false
	}
	switch {
	case result.Result == wdk.PostedTxIDResultSuccess:
		c.counts.SweptAccepted++
	case result.Error == nil:
		c.counts.SweptRefused++
	default:
		c.r.backoff.fail(holdKey)
		c.r.logger.DebugContext(ctx, "wallet reconcile re-post got no clear answer")
		return false
	}
	c.r.backoff.clear(holdKey)
	if err := c.r.store.SetKeyValue(ctx, key, []byte(c.now.UTC().Format(time.RFC3339Nano))); err != nil {
		c.r.logger.DebugContext(ctx, "wallet reconcile re-post time not written", "error_class", netguard.ErrorClass(err))
	}
	c.r.logger.DebugContext(ctx, "wallet reconcile re-posted a sweep", "accepted", result.Result == wdk.PostedTxIDResultSuccess)
	return true
}

// repostWalletTx posts a stored signed transaction again through the
// wallet's post path, walking the broadcaster even when this process
// already recorded the transaction as accepted, and returns that walk's own
// answer. walked is false when no walk can reach the network: no
// broadcaster, or one without an ARC client.
func (s *AnvilServices) repostWalletTx(ctx context.Context, txid string, tx *transaction.Transaction) (result wdk.PostedTxID, walked bool) {
	if s == nil || s.broadcaster == nil || !s.broadcaster.ARCConfigured() || tx == nil {
		return wdk.PostedTxID{}, false
	}
	result = s.broadcasts.doFresh(txid, func() wdk.PostedTxID {
		return s.runWalletPost(ctx, txid, func() wdk.PostedTxID {
			posted, _ := s.submitWalletTransaction(ctx, txid, tx)
			return posted
		})
	})
	return result, true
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
// same material the toolbox posts from. Nil when anything is missing or
// damaged; a panic in the rebuild is nil too.
func sweepTransaction(it *reconcileItem) (tx *transaction.Transaction) {
	defer func() {
		if recovered := recover(); recovered != nil {
			tx = nil
		}
	}()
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
	beef, err := reconcileBEEF(inputBEEF)
	if err != nil || beef == nil {
		return nil
	}
	if _, err := beef.MergeRawTx(it.known.RawTx, nil); err != nil {
		return nil
	}
	tx = beef.FindTransactionForSigning(it.txid)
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
