package wallet

import (
	"context"
	"fmt"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// The failed-transaction backfill runs in every cycle, after the pending
// pass. It pages the wallet's failed transactions with its own cursor, at
// most a batch per cycle, and wraps at the end of a pass. For each failed T:
//
//   - T has a dead record: T's still-listed outputs are relinquished
//     (reconcile_relinquish.go);
//   - T has no record: T is assessed with the pending pass's own evidence
//     and decision code (assess). Proven dead (CONFLICT-D or DEAD-ANCESTOR),
//     a dead record marked Backfill is written, then T's outputs are
//     relinquished. Not proven, or any fault: T is left alone, counted
//     failed_unproven;
//   - T is mined, seen, or spent by itself: never relinquished, counted
//     failed_live. That is a failed but real transaction, not repaired here.
//
// A T with nothing listed is examined only when it has no record and a
// wallet child spends one of its outputs: its record lets the child resolve
// as DEAD-ANCESTOR on a later pending pass (R-G). A conflict that is T's
// malleated twin leaves T and its outputs alone (R-L). Relinquish calls and
// records take the cycle's verdict budget; lookups take what the pending pass
// left of the lookup budget. One row's fault is that row's error and the
// pass moves on; only a failed read of the failed scope or of its cursor
// fails the backfill. Rows left unsettled feed Settled as the pending pass's
// do, through their own pass (Reconciler.fill).

// The backfill's holds, in the per-key backoff, spare the lookups of a row
// whose outcome cannot change soon: a live T, a malleated twin, and a T not
// proven dead whose evidence was settled. The unproven hold carries the
// record generation, so a new dead record, which can prove a T by ancestry,
// releases every such hold.
func fillLiveKey(txid string) string { return "backfill-live:" + txid }
func fillTwinKey(txid string) string { return "backfill-twin:" + txid }

func (c *reconcileCycle) fillUnprovenKey(txid string) string {
	return fmt.Sprintf("backfill-unproven:%d:%s", c.r.recordGen, txid)
}

// backfill runs the backfill's part of the cycle. main is the pending
// pass's outcome, marked dirty when the backfill writes a record.
func (c *reconcileCycle) backfill(ctx context.Context, main *cycleOutcome) (*cycleOutcome, error) {
	store := c.r.store
	// The pending pass's dead verdicts have been applied: a parent is dead
	// for the backfill only by its record, or by a record written below.
	c.dead = make(map[string]DeadTxRecord)
	c.unsettled = nil
	c.main = main
	answers := c.ev.answers
	cursor, err := readCursorAt(ctx, store, reconcileFillCursorKey)
	if err != nil {
		return nil, fmt.Errorf("read reconcile backfill cursor: %w", err)
	}
	c.fillAt = cursor
	fill := &cycleOutcome{started: cursor.LastID == 0}
	total, err := store.FailedCount(ctx)
	if err != nil {
		return nil, fmt.Errorf("count failed wallet transactions: %w", err)
	}
	page, err := seekPage(ctx, store.FailedPage, "failed", cursor, total, c.r.cfg.Batch)
	if err != nil {
		return nil, err
	}
	items, parents, err := c.load(ctx, page.rows)
	if err != nil {
		return nil, err
	}

	examined := 0
	for _, it := range items {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if c.queued >= c.r.cfg.Verdicts || !c.fillRow(ctx, it, parents) {
			break
		}
		examined++
	}
	c.counts.BackfillExamined = examined

	next := c.fillAt
	if examined > 0 {
		next = reconcileCursor{Offset: page.first + examined, LastID: items[examined-1].row.ID, Dirty: c.fillAt.Dirty}
	}
	fill.total = total
	if examined == len(items) && page.end {
		fill.ended, fill.endedDirty = true, c.fillAt.Dirty
		next = reconcileCursor{}
	}
	fill.dirty = next.Dirty
	fill.remaining = max(total-int64(next.Offset), 0)
	if next != c.fillWritten(cursor) {
		if err := writeCursorAt(ctx, store, reconcileFillCursorKey, next); err != nil {
			return nil, fmt.Errorf("write reconcile backfill cursor: %w", err)
		}
	}
	fill.unsettled = c.unsettled
	fill.answers = c.ev.answers - answers
	return fill, nil
}

// fillWritten is the backfill cursor as stored: the one read, or its dirty
// mark when one was written this cycle.
func (c *reconcileCycle) fillWritten(read reconcileCursor) reconcileCursor {
	if c.fillMarked && read.LastID != 0 {
		read.Dirty = true
	}
	return read
}

// fillRow examines one failed T. It reports false, leaving T for the next
// cycle, when T's next step no longer fits what is left of a budget.
func (c *reconcileCycle) fillRow(ctx context.Context, it *reconcileItem, parents reconcileParents) bool {
	c.rowFaults = c.ev.faults
	if it.hash == nil {
		return c.fillError(it, false)
	}
	record, err := readDeadRecord(ctx, c.r.store, it.txid)
	if err != nil {
		c.r.logger.DebugContext(ctx, "wallet reconcile dead record unreadable", "txid", it.txid, "error", err)
		return c.fillError(it, false)
	}
	listed, child, err := c.fillOutputs(ctx, it.row.ID)
	if err != nil {
		c.r.logger.DebugContext(ctx, "wallet reconcile outputs not read", "txid", it.txid, "error", err)
		return c.fillError(it, false)
	}
	if !listed && (record != nil || !child) {
		return true // nothing to release, and no child waits on a record
	}
	switch {
	case c.r.backoff.held(fillLiveKey(it.txid)):
		c.counts.FailedLive++
		return true
	case c.r.backoff.held(fillTwinKey(it.txid)):
		c.counts.Malleated++
		return true
	case record == nil && c.r.backoff.held(c.fillUnprovenKey(it.txid)):
		c.counts.FailedUnproven++
		return true
	case it.known == nil || it.tx == nil:
		return c.fillError(it, false)
	}
	// Mined by this node's own evidence: a completed known row, a stored
	// path, or a stored proof that checks against local headers.
	if it.known.Status == wdk.ProvenTxStatusCompleted || len(it.known.MerklePath) > 0 {
		return c.fillLive(it)
	}
	proof, err := c.r.services.storedPath(ctx, it.hash, it.txid)
	switch {
	case err != nil:
		return c.fillError(it, false)
	case proof != nil:
		return c.fillLive(it)
	case record != nil:
		return c.fillRecorded(ctx, it, record)
	}
	return c.fillProve(ctx, it, parents)
}

// fillOutputs reports whether one of T's outputs is still listed (linked to
// a basket or fundable), and whether a wallet child spends one of them.
func (c *reconcileCycle) fillOutputs(ctx context.Context, rowID uint) (listed, child bool, err error) {
	for offset := 0; ; offset += reconcileRelinquishChunk {
		outputs, err := c.r.store.TxOutputs(ctx, rowID, offset, reconcileRelinquishChunk)
		if err != nil {
			return false, false, err
		}
		ids := make([]uint, 0, len(outputs))
		for _, output := range outputs {
			if output == nil {
				continue
			}
			if output.BasketName != nil {
				return true, child, nil
			}
			child = child || output.SpentBy != nil
			ids = append(ids, output.ID)
		}
		rows, err := c.r.store.UserUTXOs(ctx, ids)
		if err != nil {
			return false, false, err
		}
		if len(rows) > 0 {
			return true, child, nil
		}
		if len(outputs) < reconcileRelinquishChunk {
			return false, child, nil
		}
	}
}

// fillRecorded relinquishes the outputs of a T with a dead record, once a
// fresh probe positively neither sees T nor finds it mined (an unclear probe
// is a fault), and, for a direct conflict, once the conflict reads as no
// malleated twin of T (R-L).
func (c *reconcileCycle) fillRecorded(ctx context.Context, it *reconcileItem, record *DeadTxRecord) bool {
	need := 2 // the probe, and a proof fetch when a source names a block
	if _, cached := c.ev.conflicts[record.Root]; record.Ancestor == "" && !cached {
		need++ // the conflict's proof, for its transaction
	}
	switch {
	case need > c.r.cfg.Lookups:
		c.counts.TooWide++
		c.unsettle(it, false)
		return true
	case need > c.ev.remaining:
		return false
	}
	proof, seen, fault := c.ev.probe(ctx, it.hash, it.txid)
	switch {
	case proof != nil || seen == seenYes || seen == seenMinedUnproven:
		return c.fillLive(it)
	case fault || seen != seenNo: // a source failed or was unclear
		return c.fillError(it, true)
	}
	if record.Ancestor == "" {
		facts := c.ev.conflictDepth(ctx, record.Root)
		switch {
		case facts.fault || facts.tx == nil:
			c.ev.faults++
			return c.fillError(it, true)
		case malleatedTwin(it.tx, facts.tx):
			c.counts.Malleated++
			c.r.backoff.fail(fillTwinKey(it.txid))
			return true
		}
	}
	return c.fillRelinquish(ctx, it)
}

// fillProve assesses a failed T with no record. Only CONFLICT-D or
// DEAD-ANCESTOR writes a record; nothing else touches T.
func (c *reconcileCycle) fillProve(ctx context.Context, it *reconcileItem, parents reconcileParents) bool {
	decision, status := c.assess(ctx, it, parents, 0)
	switch status {
	case assessOverBudget:
		return false
	case assessTooWide:
		c.counts.TooWide++
		c.unsettle(it, false)
		return true
	}
	c.r.logger.DebugContext(ctx, "wallet reconcile backfill decision", "txid", it.txid, "row", rowNumber(decision.row))
	switch {
	case it.seen == seenYes || it.seen == seenMinedUnproven || decision.contradiction,
		decision.row == rowMined, decision.row == rowSelf, decision.row == rowSeen:
		return c.fillLive(it)
	case decision.row == rowMalleated:
		c.counts.Malleated++
		c.r.backoff.fail(fillTwinKey(it.txid))
		return true
	case decision.row == rowConflict, decision.row == rowDeadAncestor:
		return c.fillRecord(ctx, it, decision)
	case decision.row == rowWaitingParent && decision.recordFault:
		return c.fillError(it, false)
	case decision.row == rowShallow, decision.row == rowError:
		c.counts.FailedUnproven++
		c.unsettle(it, c.ev.faults > c.rowFaults)
		return true
	}
	// Waiting on a wallet parent, or every input unspent: settled, held.
	c.counts.FailedUnproven++
	c.r.backoff.fail(c.fillUnprovenKey(it.txid))
	return true
}

// fillRecord writes the dead record of a T the backfill proved dead, then
// relinquishes its outputs. Both passes are marked dirty first: the record
// can resolve a row either pass already examined.
func (c *reconcileCycle) fillRecord(ctx context.Context, it *reconcileItem, decision reconcileDecision) bool {
	if c.queued >= c.r.cfg.Verdicts {
		return false
	}
	if err := c.markForRecord(ctx); err != nil {
		c.r.logger.DebugContext(ctx, "wallet reconcile cursor not marked", "error", err)
		return c.fillError(it, false)
	}
	record := DeadTxRecord{Root: decision.competing, Depth: decision.depth, Ancestor: decision.parent, At: c.now.UTC(), Backfill: true}
	if err := writeDeadRecord(ctx, c.r.store, it.txid, record); err != nil {
		c.r.logger.DebugContext(ctx, "wallet reconcile dead record not written", "txid", it.txid, "error", err)
		return c.fillError(it, false)
	}
	c.queued++
	c.recorded++
	c.r.recordGen++
	c.dead[it.txid] = record
	c.strandedAt = append(c.strandedAt, decision.strandedAt...)
	c.counts.BackfillProven++
	return c.fillRelinquish(ctx, it)
}

// fillRelinquish relinquishes all of T's listed outputs within the verdict
// budget. Outputs left listed keep T unsettled; a spent budget leaves T for
// the next cycle.
func (c *reconcileCycle) fillRelinquish(ctx context.Context, it *reconcileItem) bool {
	result, err := c.relinquish(ctx, it.row.ID, it.txid, c.takeVerdict, 0)
	c.counts.Relinquished += result.relinquished
	c.counts.RelinquishWaiting += result.waiting
	switch {
	case err != nil:
		c.r.logger.DebugContext(ctx, "wallet reconcile outputs not read", "txid", it.txid, "error", err)
		return c.fillError(it, false)
	case !result.done:
		return false
	case result.waiting > 0:
		c.unsettle(it, false)
	}
	return true
}

func (c *reconcileCycle) takeVerdict() bool {
	if c.queued >= c.r.cfg.Verdicts {
		return false
	}
	c.queued++
	return true
}

func (c *reconcileCycle) fillLive(it *reconcileItem) bool {
	c.counts.FailedLive++
	c.r.backoff.fail(fillLiveKey(it.txid))
	return true
}

func (c *reconcileCycle) fillError(it *reconcileItem, upstream bool) bool {
	c.counts.BackfillErrors++
	c.unsettle(it, upstream)
	return true
}

// markForRecord marks both passes dirty before the backfill's first record
// of the cycle: its own cursor, and the pending pass, whose ended pass this
// cycle cannot settle and whose running pass is marked in its cursor.
func (c *reconcileCycle) markForRecord(ctx context.Context) error {
	if c.fillMarked {
		return nil
	}
	if c.fillAt.LastID != 0 && !c.fillAt.Dirty {
		mark := c.fillAt
		mark.Dirty = true
		if err := writeCursorAt(ctx, c.r.store, reconcileFillCursorKey, mark); err != nil {
			return err
		}
	}
	c.fillAt.Dirty = true
	switch main := c.main; {
	case main.ended:
		main.endedDirty = true
	case c.mainNext.LastID != 0 && !c.mainNext.Dirty:
		mark := c.mainNext
		mark.Dirty = true
		if err := writeCursor(ctx, c.r.store, mark); err != nil {
			return err
		}
		c.mainNext, main.dirty = mark, true
	}
	c.fillMarked = true
	return nil
}

// markFillDirty marks the backfill's running pass dirty before the pending
// pass writes dead records: a failed T the backfill already passed may now
// be provable dead by ancestry.
func (c *reconcileCycle) markFillDirty(ctx context.Context) error {
	cursor, err := readCursorAt(ctx, c.r.store, reconcileFillCursorKey)
	if err != nil {
		return fmt.Errorf("read reconcile backfill cursor: %w", err)
	}
	if cursor.LastID == 0 || cursor.Dirty {
		return nil
	}
	cursor.Dirty = true
	if err := writeCursorAt(ctx, c.r.store, reconcileFillCursorKey, cursor); err != nil {
		return fmt.Errorf("write reconcile backfill cursor: %w", err)
	}
	return nil
}
