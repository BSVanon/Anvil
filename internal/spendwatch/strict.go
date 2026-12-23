package spendwatch

import (
	"context"

	"github.com/BSVanon/Anvil/internal/txsource"
)

// CheckUnspentEverywhere checks each configured provider without consulting
// the answer cache. An unavailable or unverifiable answer refuses the coin.
// A verified report naming the same transaction is also eligible when
// retrying an already-durable transaction.
func (w *Watcher) CheckUnspentEverywhere(ctx context.Context, outpoint, retryTxID string) bool {
	key, txid, vout, ok := normalize(outpoint)
	if !ok || len(w.names) == 0 {
		return false
	}
	if _, bounded := ctx.Deadline(); !bounded {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, resolveWithoutDeadlineTimeout)
		defer cancel()
	}
	if err := w.lim.wait(ctx); err != nil {
		return false
	}
	eligible := true
	var paced []txsource.PacedProvider
	for i := range w.names {
		r, err := w.ask(ctx, i, key, txid, vout)
		if err != nil {
			return false
		}
		if r.refusal != nil && !r.refusal.DailyCap && !r.refusal.Cooldown {
			paced = append(paced, txsource.PacedProvider{Index: i, Until: r.refusal.Until})
		} else if !r.usable || (r.ans.spent && r.ans.txid != retryTxID) {
			eligible = false
		}
	}
	_, err := txsource.WaitForPacedProviders(ctx, paced, func(i int) (bool, *txsource.GateRefusal, error) {
		r, err := w.ask(ctx, i, key, txid, vout)
		if r.refusal != nil && !r.refusal.DailyCap && !r.refusal.Cooldown {
			return false, r.refusal, err
		}
		eligible = eligible && r.usable && (!r.ans.spent || r.ans.txid == retryTxID)
		return false, nil, err
	})
	return eligible && err == nil && ctx.Err() == nil
}
