package wallet

import (
	"context"
	"fmt"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// reorgPass examines the completed wallet transactions whose known row the
// toolbox's reorg handler moved to status reorg (reconcile_reorg.go), with
// the pending pass's own evidence and decision code (evaluate, assess,
// decide), under the same rules:
//
//   - a header-checked proof on this node's chain completes T again (MINED);
//   - CONFLICT-D (a conflict mined at least the conflict depth deep, its
//     block pinned right before each write) or DEAD-ANCESTOR fails T through
//     the external status update, its dead record written first; T's outputs
//     then leave funding (relinquishFast, finished by the backfill);
//   - anything else leaves T alone: seen, every input unspent, waiting on a
//     wallet parent, or an error.
//
// Such a T is never young and never swept, and a stored proof whose root is
// not the local header root at its height (the orphaned block's) counts as
// none; any other unusable stored proof is an error, counted bad_proof.
//
// The pass pages the known rows in status reorg, a batch per cycle, with its
// own cursor (reorgCursor), sharing the cycle's lookup and verdict budgets.
// Rows of other transactions, and of wallet rows that are not completed (the
// pending pass and the backfill examine those), are passed over. A pass
// starts at once from the first row when its cursor is marked due (a reorg
// was handed to the toolbox, in this cycle or in one that failed, or the
// last pass's rows moved under it), continues every cycle while it is
// mid-way, and otherwise starts once an interval after the last published
// one ended (Reconciler.publishReorg). It settles by the pending pass's
// rules (reconcilePass).
//
// Rows are paged by offset in txid order, so a row that leaves status reorg
// by another route during the pass (the pending pass, an external update)
// can make a later row be passed over. The pass counts the rows in status
// reorg when it starts and when it ends: a count that differs from the start
// less the rows its own verdicts moved out ends the pass unsettled, and the
// next one is due at once.
func (c *reconcileCycle) reorgPass(ctx context.Context, rs reorgStore) (*cycleOutcome, error) {
	store := c.r.store
	cursor, err := readReorgCursor(ctx, store)
	if err != nil {
		return nil, fmt.Errorf("read reorg cursor: %w", err)
	}
	if !cursor.Mid && !cursor.Due && c.now.Before(c.r.reorgNext) {
		return nil, nil
	}
	c.r.reorgWork = true
	if cursor.Due {
		cursor = reorgCursor{Due: true, Dirty: cursor.Dirty}
	}
	outcome := &cycleOutcome{started: !cursor.Mid}
	if outcome.started {
		if cursor.Start, err = rs.ReorgCount(ctx); err != nil {
			return nil, fmt.Errorf("count reorged transactions: %w", err)
		}
	}
	known, err := rs.ReorgPage(ctx, cursor.Offset, c.r.cfg.Batch)
	if err != nil {
		return nil, fmt.Errorf("read reorged transactions: %w", err)
	}
	page, at, err := c.reorgRows(ctx, known)
	if err != nil {
		return nil, err
	}
	items, parents, err := c.load(ctx, page)
	if err != nil {
		return nil, err
	}

	consumed, examined := len(known), 0
	for i, it := range items {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		it.reorg = true
		if c.queued >= c.r.cfg.Verdicts || !c.evaluate(ctx, it, parents) {
			consumed = at[i]
			break
		}
		examined++
	}
	c.counts.ReorgExamined = examined

	dirty := cursor.Dirty
	if len(c.dead) > 0 {
		// A dead record can resolve a row either other pass already examined.
		dirty = true
		c.recorded += len(c.dead)
		c.r.recordGen++
		for _, key := range []string{reconcileCursorKey, reconcileFillCursorKey} {
			if err := markCursorDirty(ctx, store, key); err != nil {
				return nil, err
			}
		}
	}
	c.applyVerdicts(ctx)

	// Rows whose verdict landed left status reorg: the rows after them moved up.
	next := reorgCursor{Mid: true, Offset: max(cursor.Offset+consumed-c.left, 0), Dirty: dirty,
		Start: cursor.Start, Left: cursor.Left + c.left}
	if consumed == len(known) && len(known) < c.r.cfg.Batch {
		count, err := rs.ReorgCount(ctx)
		if err != nil {
			return nil, fmt.Errorf("count reorged transactions: %w", err)
		}
		moved := count != next.Start-int64(next.Left)
		outcome.ended, outcome.endedDirty = true, dirty || moved
		next = reorgCursor{Due: moved}
	}
	outcome.dirty = next.Dirty
	if next != cursor {
		if err := writeReorgCursor(ctx, store, next); err != nil {
			return nil, fmt.Errorf("write reorg cursor: %w", err)
		}
	}
	outcome.unsettled = c.unsettled
	return outcome, nil
}

// reorgRows picks the completed wallet rows of a page of reorged known rows,
// in page order, with each one's index in the page.
func (c *reconcileCycle) reorgRows(ctx context.Context, known []*entity.KnownTx) ([]*entity.Transaction, []int, error) {
	txids := make([]string, 0, len(known))
	for _, row := range known {
		if row != nil {
			txids = append(txids, row.TxID)
		}
	}
	wallet, err := c.r.store.WalletTxs(ctx, txids)
	if err != nil {
		return nil, nil, fmt.Errorf("read reorged wallet transactions: %w", err)
	}
	page := make([]*entity.Transaction, 0, len(known))
	at := make([]int, 0, len(known))
	for i, row := range known {
		if row == nil {
			continue
		}
		if tx := wallet[row.TxID]; tx != nil && tx.Status == wdk.TxStatusCompleted {
			page = append(page, tx)
			at = append(at, i)
		}
	}
	return page, at, nil
}

// markCursorDirty marks the running pass whose cursor is kept at key dirty:
// the pending pass's, or the backfill's. A pass not yet begun is left alone:
// it examines every row after the mark.
func markCursorDirty(ctx context.Context, store reconcileStore, key string) error {
	cursor, err := readCursorAt(ctx, store, key)
	if err != nil {
		return fmt.Errorf("read reconcile cursor: %w", err)
	}
	if cursor.LastID == 0 || cursor.Dirty {
		return nil
	}
	cursor.Dirty = true
	if err := writeCursorAt(ctx, store, key, cursor); err != nil {
		return fmt.Errorf("write reconcile cursor: %w", err)
	}
	return nil
}
