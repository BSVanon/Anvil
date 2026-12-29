package wallet

import (
	"context"
	"sync/atomic"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// A dead transaction T's outputs leave funding through the wallet's
// canonical relinquishOutput (BRC-100). The toolbox unlinks the output from
// its basket and deletes its row from the fundable index, user_utxos, which
// is the only place funding selects from (go-wallet-toolbox v0.192.3,
// repo/utxos.go). Until then T's change can still be picked as an input. The
// toolbox keeps a row that an unsigned action has reserved; such an output
// is not touched here, is counted waiting, and is tried again by the
// backfill on a later cycle (reconcile_backfill.go).
//
// T is dead when it holds this reconciler's dead record and the toolbox has
// failed it. Nothing is ever restored: no abort, unfail or output
// re-creation.

// reconcileRelinquishChunk is how many outputs are read, and how many
// fundable rows are looked up, at a time.
const reconcileRelinquishChunk = 100

// reconcileBudget is a share of the cycle's verdict budget that concurrent
// verdict workers take from.
type reconcileBudget struct {
	limit int64
	used  atomic.Int64
}

func (b *reconcileBudget) take() bool {
	if b.used.Add(1) <= b.limit {
		return true
	}
	b.used.Add(-1)
	return false
}

// relinquishResult is one relinquish run over T's outputs.
type relinquishResult struct {
	relinquished int  // outputs whose fundable row is gone after the call
	waiting      int  // outputs left listed: reserved, refused, or not seen gone
	done         bool // every output of T was looked at
	moved        bool // the conflict's block no longer held around a release: the rest is left listed
}

// relinquish releases dead T's still-listed outputs from funding. It reads
// the outputs reconcileRelinquishChunk at a time, up to chunks chunks (0 for
// all of them). An output is listed while it is linked to a basket or has a
// fundable row. An output whose fundable row an action has reserved is not
// touched. Each call takes one unit from take, and when take refuses the run
// stops, not done. An output counts as relinquished only once its fundable
// row reads back gone. A failed storage read ends the run with an error.
//
// pin is the block T's verdict rests on: the direct conflict's, or the root
// conflict's that a dead ancestor's record carries. Right before each
// RelinquishOutput call, and again right after it, pin's block must still be
// the active chain's block at its height at least the conflict depth deep
// (conflictHolds, reconcile_pin.go). Otherwise the run stops, moved and not
// done: nothing more of T is released this cycle. A release whose check
// after the call failed has still been made, since nothing is ever restored.
func (c *reconcileCycle) relinquish(ctx context.Context, rowID uint, txid string, pin conflictPin, take func() bool, chunks int) (relinquishResult, error) {
	var result relinquishResult
	for chunk := 0; chunks == 0 || chunk < chunks; chunk++ {
		outputs, err := c.r.store.TxOutputs(ctx, rowID, chunk*reconcileRelinquishChunk, reconcileRelinquishChunk)
		if err != nil {
			return result, err
		}
		relinquished, waiting, complete, moved, err := c.relinquishChunk(ctx, txid, pin, outputs, take)
		result.relinquished += relinquished
		result.waiting += waiting
		result.moved = moved
		if err != nil || !complete {
			return result, err
		}
		if len(outputs) < reconcileRelinquishChunk {
			result.done = true
			return result, nil
		}
	}
	return result, nil
}

func (c *reconcileCycle) relinquishChunk(ctx context.Context, txid string, pin conflictPin, outputs []*entity.Output, take func() bool) (relinquished, waiting int, complete, moved bool, err error) {
	ids := make([]uint, 0, len(outputs))
	for _, output := range outputs {
		if output != nil {
			ids = append(ids, output.ID)
		}
	}
	rows, err := c.r.store.UserUTXOs(ctx, ids)
	if err != nil {
		return 0, 0, false, false, err
	}
	complete = true
	var called []uint
	for _, output := range outputs {
		if output == nil {
			continue
		}
		row := rows[output.ID]
		if output.BasketName == nil && row == nil {
			continue // not listed
		}
		if row != nil && row.ReservedByID != nil {
			waiting++ // an action in flight holds it, and the toolbox would keep its row
			continue
		}
		if !c.conflictHolds(pin) {
			complete, moved = false, true // the block moved before this release
			break
		}
		if !take() {
			complete = false
			break
		}
		basket := "" // any basket: the output may be unlinked while its row is still fundable
		if output.BasketName != nil {
			basket = *output.BasketName
		}
		if err := c.r.store.RelinquishOutput(ctx, basket, txid, output.Vout); err != nil {
			c.r.logger.DebugContext(ctx, "wallet reconcile output not relinquished", "vout", output.Vout, "error_class", netguard.ErrorClass(err))
			waiting++
			continue
		}
		called = append(called, output.ID)
		if !c.conflictHolds(pin) {
			complete, moved = false, true // the block moved during this release
			break
		}
	}
	if len(called) == 0 {
		return 0, waiting, complete, moved, nil
	}
	after, err := c.r.store.UserUTXOs(ctx, called)
	if err != nil {
		// The calls were made, but whether they took is not known.
		c.r.logger.DebugContext(ctx, "wallet reconcile relinquish not read back", "error_class", netguard.ErrorClass(err))
		return 0, waiting + len(called), complete, moved, nil
	}
	for _, id := range called {
		if after[id] != nil {
			waiting++
		} else {
			relinquished++
		}
	}
	return relinquished, waiting, complete, moved, nil
}

// relinquishFast is the fast path right after T's failure landed. T's first
// chunk of outputs is released from funding within the cycle's verdict
// budget, once T's wallet row reads back failed. The backfill finishes what
// it leaves, so no correctness depends on it. A fault or panic here changes
// nothing about the verdict, which stands applied.
func (c *reconcileCycle) relinquishFast(ctx context.Context, it *reconcileItem) {
	defer func() {
		if recovered := recover(); recovered != nil {
			c.r.logger.DebugContext(ctx, "wallet reconcile relinquish panicked")
		}
	}()
	if it.row == nil || it.row.TxID == nil {
		return
	}
	rows, err := c.r.store.WalletTxs(ctx, []string{*it.row.TxID})
	if err != nil {
		c.r.logger.DebugContext(ctx, "wallet reconcile failed row not read back", "error_class", netguard.ErrorClass(err))
		return
	}
	row := rows[*it.row.TxID]
	if row == nil || row.ID != it.row.ID || row.Status != wdk.TxStatusFailed {
		return
	}
	if !c.pinnedFor(it) {
		return // the backfill re-checks the conflict before it releases anything
	}
	result, err := c.relinquish(ctx, row.ID, it.txid, it.decision.pin, c.fast.take, 1)
	if err != nil {
		c.r.logger.DebugContext(ctx, "wallet reconcile outputs not read", "error_class", netguard.ErrorClass(err))
	}
	it.relinquished, it.waiting = result.relinquished, result.waiting
	if result.moved {
		it.conflictMoved = true // counted conflict_moved; the backfill re-checks before it releases the rest
	}
}
