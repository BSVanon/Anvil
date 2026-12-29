package wallet

import (
	"context"
	"fmt"
	"sync"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// Wallet transactions change only through the toolbox's external status
// update, the same entry point a broadcaster's status stream uses:
//
//   - MINED with a merkle path the toolbox checks again against the chain
//     tracker (this node's headers), which completes T;
//   - DOUBLE_SPEND_ATTEMPTED with the conflicting txid, which the toolbox
//     re-checks against the wallet services before it fails T. The failure
//     (FailKnownTxAsDoubleSpend) keeps T's inputs claimed.
//
// Nothing else in the toolbox is written, and no abort, unfail or output
// re-creation is called.
const (
	reconcileStatusMined       = "MINED"
	reconcileStatusDoubleSpend = "DOUBLE_SPEND_ATTEMPTED"
)

// applyVerdicts applies the cycle's verdicts in waves, with at most workers
// toolbox calls at a time. A dead T whose dead parent was decided in this
// cycle waits for the parent's failure to land; when the parent's failure
// does not land, T is left alone and counted as an error, or, when the
// parent's write was skipped because its root conflict's block moved, counted
// conflict_moved and left waiting, like the parent. A verdict not applied is
// unsettled for the pass.
//
// The releases right after a failure (relinquishFast) share what is left of
// the verdict budget, and what they take is added to it once all waves end.
func (c *reconcileCycle) applyVerdicts(ctx context.Context) {
	c.fast.limit = int64(max(c.r.cfg.Verdicts-c.queued, 0))
	c.fast.used.Store(0)
	defer func() { c.queued += int(c.fast.used.Load()) }()
	var mu sync.Mutex
	applied := make(map[string]bool)
	failed := make(map[string]bool)
	moved := make(map[string]bool) // failed because a root conflict's block moved
	pending := c.verdicts
	for len(pending) > 0 {
		var wave, next []*reconcileItem
		for _, it := range pending {
			switch {
			case it.after == "" || applied[it.after]:
				wave = append(wave, it)
			case moved[it.after]:
				failed[it.txid], moved[it.txid] = true, true
				c.conflictMoved(it)
			case failed[it.after]:
				failed[it.txid] = true
				c.counts.Errors++
				c.unsettle(it, false)
			default:
				next = append(next, it)
			}
		}
		if len(wave) == 0 {
			for _, it := range next {
				failed[it.txid] = true
				c.counts.Errors++
				c.unsettle(it, false)
			}
			return
		}
		sem := make(chan struct{}, max(c.r.cfg.Workers, 1))
		var wg sync.WaitGroup
		for _, it := range wave {
			wg.Add(1)
			sem <- struct{}{}
			go func(it *reconcileItem) {
				defer wg.Done()
				defer func() { <-sem }()
				ok := c.apply(ctx, it)
				mu.Lock()
				defer mu.Unlock()
				if ok {
					if it.conflictMoved {
						c.counts.ConflictMoved++ // the fast release, skipped; the backfill re-checks
					}
					applied[it.txid] = true
					c.left++
					c.countApplied(it)
				} else {
					failed[it.txid] = true
					if it.conflictMoved {
						moved[it.txid] = true
						c.conflictMoved(it)
					} else {
						c.counts.Errors++
						c.unsettle(it, false)
					}
				}
			}(it)
		}
		wg.Wait()
		pending = next
	}
}

func (c *reconcileCycle) countApplied(it *reconcileItem) {
	switch it.decision.row {
	case rowMined:
		c.counts.Mined++
	case rowConflict:
		c.counts.FailedConflict++
		c.strandedAt = append(c.strandedAt, it.decision.strandedAt...)
	case rowDeadAncestor:
		c.counts.FailedAncestry++
		c.strandedAt = append(c.strandedAt, it.decision.strandedAt...)
	}
	c.counts.Relinquished += it.relinquished
	c.counts.RelinquishWaiting += it.waiting
	if it.handlerPanicked {
		c.counts.HandlerPanics++
	}
}

// apply runs one verdict and reports whether the toolbox applied it. A panic
// in the toolbox call is contained: the verdict counts as not applied.
func (c *reconcileCycle) apply(ctx context.Context, it *reconcileItem) (ok bool) {
	defer func() {
		if recovered := recover(); recovered != nil {
			c.r.logger.ErrorContext(ctx, "wallet reconcile verdict panicked")
			ok = false
		}
	}()
	if it.decision.row == rowMined {
		return c.applyMined(ctx, it)
	}
	return c.applyDead(ctx, it)
}

// applyMined completes T with its header-checked proof. The toolbox checks
// the path's root against the chain tracker again before it stores it.
func (c *reconcileCycle) applyMined(ctx context.Context, it *reconcileItem) bool {
	header := it.proof.BlockHeader
	statuses, err := c.r.store.ProcessExternalTxStatusUpdate(ctx, wdk.BroadcastStatusEvent{
		TxID:        it.txid,
		Status:      reconcileStatusMined,
		MerklePath:  it.proof.MerklePath.Hex(),
		BlockHeight: header.Height,
		BlockHash:   header.Hash,
	})
	if err != nil {
		c.r.logger.DebugContext(ctx, "wallet reconcile completion refused", "error_class", netguard.ErrorClass(err))
		return false
	}
	return c.landed(ctx, it.txid, statuses, wdk.ProvenTxStatusCompleted)
}

// applyDead fails T, proven dead by CONFLICT-D or DEAD-ANCESTOR. In order:
// the verdict cache holds "unknown" for T, so the toolbox's network re-check
// of T (the only txid it re-checks) rests on this cycle's evidence and never
// reaches the probe; the dead record is written, so a crash before the
// toolbox call repeats harmlessly; then the toolbox fails T. The hold ends
// when applyDead returns, or panics; it outlives the toolbox re-check and
// notification. A failure the toolbox did not apply drops it. Once
// the failure has landed, T's outputs start leaving funding (relinquishFast,
// the fast path; the backfill finishes it) and the handler is told.
func (c *reconcileCycle) applyDead(ctx context.Context, it *reconcileItem) (ok bool) {
	decision := it.decision
	if !c.r.cache.hold(it.txid) {
		c.r.logger.DebugContext(ctx, "wallet reconcile verdict cache is full")
		return false
	}
	defer func() { c.r.cache.release(it.txid, ok) }()
	if !c.pinnedFor(it) {
		return false
	}
	record := decision.deadRecord(c.now.UTC())
	if err := writeDeadRecord(ctx, c.r.store, it.txid, record); err != nil {
		c.r.logger.DebugContext(ctx, "wallet reconcile dead record not written", "error_class", netguard.ErrorClass(err))
		return false
	}
	extra := fmt.Sprintf("conflict depth=%d", decision.depth)
	if decision.row == rowDeadAncestor {
		extra = "ancestor dead"
	}
	if !c.pinnedFor(it) {
		return false // the record stays: a child counts it only once T has failed, and while its pin holds
	}
	statuses, err := c.r.store.ProcessExternalTxStatusUpdate(ctx, wdk.BroadcastStatusEvent{
		TxID:         it.txid,
		Status:       reconcileStatusDoubleSpend,
		CompetingTxs: []string{decision.competing},
		ExtraInfo:    extra,
	})
	if err != nil || !c.landed(ctx, it.txid, statuses, wdk.ProvenTxStatusDoubleSpend) {
		c.r.logger.DebugContext(ctx, "wallet reconcile failure not applied", "error_class", netguard.ErrorClass(err))
		return false
	}
	c.relinquishFast(ctx, it)
	if handler := c.r.deadHandler(); handler != nil {
		it.handlerPanicked = c.tellDead(ctx, handler, it.txid, record)
	}
	return true
}

// pinnedFor reports whether a write for T's verdict may go ahead: only while
// the root conflict's block still holds (reconcile_pin.go), the conflict's
// own for CONFLICT-D, the one inherited from the parent's record for
// DEAD-ANCESTOR. A pin that no longer holds, or none, marks T, so it is
// counted conflict_moved.
func (c *reconcileCycle) pinnedFor(it *reconcileItem) bool {
	if c.conflictHolds(it.decision.pin) {
		return true
	}
	it.conflictMoved = true
	return false
}

// tellDead calls the dead-transaction handler for a failure that landed. A
// panic in the handler changes nothing about the verdict, which stands
// applied: it is logged at debug and counted.
func (c *reconcileCycle) tellDead(ctx context.Context, handler DeadTxHandler, txid string, record DeadTxRecord) (panicked bool) {
	defer func() {
		if recovered := recover(); recovered != nil {
			c.r.logger.DebugContext(ctx, "wallet reconcile dead-transaction handler panicked")
			panicked = true
		}
	}()
	handler(ctx, txid, record)
	return false
}

// landed reports whether the toolbox now holds want for txid: from the
// statuses the update returned, or else from the known-transaction row read
// back (the update returns nothing when the row was already there).
func (c *reconcileCycle) landed(ctx context.Context, txid string, statuses []wdk.TxSynchronizedStatus, want wdk.ProvenTxReqStatus) bool {
	for _, status := range statuses {
		if status.TxID == txid && status.Status == want {
			return true
		}
	}
	rows, err := c.r.store.KnownTxs(ctx, []string{txid})
	if err != nil {
		return false
	}
	row := rows[txid]
	return row != nil && row.Status == want
}
