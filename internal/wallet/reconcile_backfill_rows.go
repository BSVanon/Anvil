package wallet

import (
	"context"

	"github.com/BSVanon/Anvil/internal/netguard"
)

// The backfill's per-row outcomes (reconcile_backfill.go): a recorded T's
// release, a T with no record assessed for a proof, the record written for
// one proven dead, and the release itself.

// fillRecorded relinquishes the outputs of a T with a dead record, once a
// fresh probe positively neither sees T nor finds it mined (an unclear probe
// is a fault), and, for a direct conflict, once the conflict reads as no
// malleated twin of T (R-L) and its checked proof still puts it at least the
// conflict depth deep in a block that holds right before the release
// (reconcile_pin.go); for a dead ancestor, once the root conflict pin its
// record carries still holds. A conflict now shallower, or whose block moved,
// or an ancestor record with no pin, leaves T's outputs listed and T
// unsettled, counted conflict_moved.
func (c *reconcileCycle) fillRecorded(ctx context.Context, it *reconcileItem, record *DeadTxRecord) bool {
	need := 2 // the probe, and a proof fetch when a source names a block
	if _, cached := c.ev.conflicts[record.Root]; record.Ancestor == "" && !cached {
		need++ // the conflict's proof, for its transaction
	}
	switch {
	case need > c.r.cfg.Lookups: // a recorded T is never wide: the budget is short
		c.lookupShort(it)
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
		case !c.conflictHolds(facts.pin): // its block, at least the conflict depth deep
			c.conflictMoved(it)
			return true
		}
		return c.fillRelinquish(ctx, it, facts.pin)
	} else if !c.conflictHolds(record.rootPin()) {
		c.conflictMoved(it)
		return true
	}
	return c.fillRelinquish(ctx, it, record.rootPin())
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
	case assessShort:
		c.lookupShort(it)
		return true
	}
	c.r.logger.DebugContext(ctx, "wallet reconcile backfill decision", "row", rowNumber(decision.row))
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
	case decision.row == rowWaitingParent && decision.pinMoved:
		c.conflictMoved(it) // a parent's root conflict no longer holds
		return true
	case decision.row == rowShallow, decision.row == rowError:
		c.counts.FailedUnproven++
		c.unsettle(it, c.ev.faults > c.rowFaults)
		return true
	}
	// Waiting on a wallet parent, or every input unspent: settled, held. A T
	// waiting only on failed wallet parents is marked terminal.
	c.counts.FailedUnproven++
	c.r.backoff.failGen(fillUnprovenKey(it.txid), c.r.recordGen)
	if decision.row == rowWaitingParent {
		c.markTerminal(ctx, it, parents)
	}
	return true
}

// fillRecord writes the dead record of a T the backfill proved dead, then
// relinquishes its outputs. Both passes are marked dirty first: the record
// can resolve a row either pass already examined. A root conflict whose
// block no longer holds right before the record is written (reconcile_pin.go)
// writes nothing and leaves T unsettled; once it no longer holds right after,
// the record stays but T is no dead parent for this cycle's later rows, and
// nothing is released.
func (c *reconcileCycle) fillRecord(ctx context.Context, it *reconcileItem, decision reconcileDecision) bool {
	if c.queued >= c.r.cfg.Verdicts {
		return false
	}
	if err := c.markForRecord(ctx); err != nil {
		c.r.logger.DebugContext(ctx, "wallet reconcile cursor not marked", "error_class", netguard.ErrorClass(err))
		return c.fillError(it, false)
	}
	if c.fillMoved(it, decision) {
		return true
	}
	record := decision.deadRecord(c.now.UTC())
	record.Backfill = true
	if err := writeDeadRecord(ctx, c.r.store, it.txid, record); err != nil {
		c.r.logger.DebugContext(ctx, "wallet reconcile dead record not written", "error_class", netguard.ErrorClass(err))
		return c.fillError(it, false)
	}
	c.queued++
	c.recorded++
	c.r.recordGen++
	c.strandedAt = append(c.strandedAt, decision.strandedAt...)
	c.counts.BackfillProven++
	if c.fillMoved(it, decision) {
		return true // the record stays; a later pass re-checks before any release
	}
	c.dead[it.txid] = record
	return c.fillRelinquish(ctx, it, decision.pin)
}

// fillMoved reports a CONFLICT-D or DEAD-ANCESTOR whose root conflict's
// block no longer holds (reconcile_pin.go), counted and left unsettled.
func (c *reconcileCycle) fillMoved(it *reconcileItem, decision reconcileDecision) bool {
	if c.conflictHolds(decision.pin) {
		return false
	}
	c.conflictMoved(it)
	return true
}

// fillRelinquish relinquishes all of T's listed outputs within the verdict
// budget, each release checked against pin, the block T's verdict rests on
// (relinquish). Outputs left listed keep T unsettled; a spent budget leaves
// T for the next cycle. A block that no longer holds around a release leaves
// the rest listed and T unsettled, counted conflict_moved; its record stays
// and a later cycle checks again before it releases anything.
func (c *reconcileCycle) fillRelinquish(ctx context.Context, it *reconcileItem, pin conflictPin) bool {
	result, err := c.relinquish(ctx, it.row.ID, it.txid, pin, c.takeVerdict, 0)
	c.counts.Relinquished += result.relinquished
	c.counts.RelinquishWaiting += result.waiting
	switch {
	case err != nil:
		c.r.logger.DebugContext(ctx, "wallet reconcile outputs not read", "error_class", netguard.ErrorClass(err))
		return c.fillError(it, false)
	case result.moved:
		c.conflictMoved(it)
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
