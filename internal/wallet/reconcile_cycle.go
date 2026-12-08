package wallet

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// reconcileItem is one pending wallet transaction T as a cycle sees it.
type reconcileItem struct {
	row      *entity.Transaction
	txid     string // lowercase display order
	hash     *chainhash.Hash
	known    *entity.KnownTx
	tx       *transaction.Transaction
	proof    *wdk.MerklePathResult
	decision reconcileDecision
	// after names a wallet parent decided dead earlier in this cycle: T's own
	// failure is applied only once the parent's has been.
	after string
	// handlerPanicked marks a failure that landed whose dead-transaction
	// handler then panicked.
	handlerPanicked bool
	// seen is the probe's sighting class, when T was probed.
	seen seenClass
	// relinquished and waiting count T's outputs released from funding right
	// after its failure landed, and those left listed (reconcile_relinquish.go).
	relinquished, waiting int
	// conflictMoved marks a CONFLICT-D whose conflict's block no longer held
	// right before a write (reconcile_pin.go): the write was skipped.
	conflictMoved bool
	// reorg marks a completed T whose proof's block left the chain
	// (reconcile_reorg_pass.go): never young, never swept.
	reorg bool
}

// reconcileCycle is the state of one cycle: one page of the pending scope.
type reconcileCycle struct {
	r         *Reconciler
	ev        *reconcileEvidence
	now       time.Time
	counts    ReconcileCounts
	dead      map[string]DeadTxRecord // decided dead this cycle, failure not yet applied
	verdicts  []*reconcileItem        // rows 2, 5 and 6, in page order
	queued    int                     // toolbox verdicts and re-posts this cycle
	left      int                     // examined rows whose verdict moved them out of scope
	unsettled []unsettledRow          // examined rows the pass cannot count as settled
	rowFaults int                     // the evidence faults before the row being examined
	// fast is the verdict budget the releases right after a failure may take
	// (reconcile_relinquish.go).
	fast reconcileBudget
	// strandedAt is the stranded outpoints of this cycle's dead verdicts that
	// landed, and of the backfill's proofs (reconcile_stranded.go).
	strandedAt []string
	// recorded counts the dead records this cycle wrote: each can resolve a
	// row either pass examined before it, so both passes are marked dirty.
	recorded int
	// mainNext is the pending pass's cursor as this cycle wrote it, and main
	// its outcome, once the backfill runs (reconcile_backfill.go).
	mainNext reconcileCursor
	main     *cycleOutcome
	// fillAt is the backfill's cursor as read, dirty once marked; fillMarked
	// says both passes were marked for a backfill record this cycle.
	fillAt     reconcileCursor
	fillMarked bool
	// The reorg step's (reconcile_reorg.go): a reorg was handed to the
	// toolbox, the catch-up refused one, or its check reached the tip clean.
	reorgHandled, reorgRefused, reorgCaught bool
}

// cycleOutcome is what one cycle reports to the loop.
type cycleOutcome struct {
	counts     ReconcileCounts
	started    bool  // this cycle began a pass: the cursor named no row
	ended      bool  // the pass ended during this cycle
	endedDirty bool  // the pass that ended failed a transaction
	dirty      bool  // the pass now running has failed a transaction
	remaining  int64 // pending rows from the new cursor to the end of the scope
	total      int64 // pending rows after this cycle's verdicts
	unsettled  []unsettledRow
	// fill is the failed-transaction backfill's own pass outcome; nil when
	// the backfill did not run (the pending pass failed first). fillErr is
	// the backfill's own failure: the cycle counts as failed.
	fill    *cycleOutcome
	fillErr error
	// recorded marks a cycle that wrote a dead record: neither pass may
	// stay settled on a judgement made before it.
	recorded bool
	// stranded is the stranded gauge read this cycle; strandedOK false when
	// it could not be read.
	stranded   int64
	strandedOK bool
	// reorg is the reorg pass's own outcome, nil when no pass ran; the flags
	// are the catch-up's (reconcile_reorg.go).
	reorg                     *cycleOutcome
	reorgRefused, reorgCaught bool
}

// runCycle reads one page of pending wallet transactions after the cursor,
// gathers evidence for each within the cycle's lookup budget, decides its
// row, applies the verdicts and moves the cursor. A storage fault ends the
// cycle with an error and changes no transaction.
func (r *Reconciler) runCycle(ctx context.Context) (cycleOutcome, error) {
	ctx = withReconcileMark(ctx)
	r.cache.reset()
	lines := r.lines.load()
	c := &reconcileCycle{r: r, now: r.now(), dead: make(map[string]DeadTxRecord)}
	c.ev = newReconcileEvidence(r.services, r.spends, r.backoff, r.cfg.ConflictDepth, r.cfg.Lookups, r.pace)
	var reorg *cycleOutcome
	var outcome cycleOutcome
	var err error
	if r.reorgStore != nil {
		reorg, err = c.reorgStep(ctx, r.reorgStore)
	}
	if err == nil {
		outcome, err = c.run(ctx)
	}
	outcome.reorg, outcome.reorgRefused, outcome.reorgCaught = reorg, c.reorgRefused, c.reorgCaught
	mainUnsettled := c.unsettled
	if err == nil {
		outcome.fill, outcome.fillErr = c.backfill(ctx, &outcome)
	}
	outcome.stranded, outcome.strandedOK = c.recordStranded(ctx)
	outcome.recorded = c.recorded > 0
	if bad := r.services.badProofCount(); bad >= r.badSeen {
		c.counts.BadProof = int(bad - r.badSeen)
		r.badSeen = bad
	}
	if dropped := r.backoff.droppedCount(); dropped >= r.dropSeen {
		c.counts.HoldsDropped = int(dropped - r.dropSeen)
		r.dropSeen = dropped
	}
	c.counts.Lookups = c.ev.used
	c.counts.ToolboxLines = r.lines.load() - lines
	outcome.counts = c.counts
	outcome.unsettled = mainUnsettled
	return outcome, err
}

func (c *reconcileCycle) run(ctx context.Context) (cycleOutcome, error) {
	var outcome cycleOutcome
	store := c.r.store
	cursor, err := readCursor(ctx, store)
	if err != nil {
		return outcome, fmt.Errorf("read reconcile cursor: %w", err)
	}
	outcome.started = cursor.LastID == 0
	total, err := store.PendingCount(ctx)
	if err != nil {
		return outcome, fmt.Errorf("count pending wallet transactions: %w", err)
	}
	page, err := c.seek(ctx, cursor, total)
	if err != nil {
		return outcome, err
	}
	items, parents, err := c.load(ctx, page.rows)
	if err != nil {
		return outcome, err
	}

	examined := 0
	for _, it := range items {
		if err := ctx.Err(); err != nil {
			return outcome, err
		}
		if c.queued >= c.r.cfg.Verdicts || !c.evaluate(ctx, it, parents) {
			break
		}
		examined++
	}
	c.counts.Examined = examined

	dirty := cursor.Dirty
	if len(c.dead) > 0 && !dirty {
		// Recorded before the first failure, so a crash cannot leave a pass
		// that failed a transaction looking clean.
		mark := cursor
		mark.Dirty = true
		if err := writeCursor(ctx, store, mark); err != nil {
			return outcome, fmt.Errorf("write reconcile cursor: %w", err)
		}
		dirty = true
	}
	if len(c.dead) > 0 {
		// A failed transaction the backfill already passed may now be
		// provable dead by ancestry: its running pass is marked too.
		c.recorded += len(c.dead)
		c.r.recordGen++
		if err := c.markFillDirty(ctx); err != nil {
			return outcome, err
		}
	}
	c.applyVerdicts(ctx)

	next := cursor
	next.Dirty = dirty
	if examined > 0 {
		next = reconcileCursor{Offset: max(page.first+examined-c.left, 0), LastID: items[examined-1].row.ID, Dirty: dirty}
	}
	outcome.total = max(total-int64(c.left), 0)
	if examined == len(items) && page.end {
		outcome.ended, outcome.endedDirty = true, dirty
		next = reconcileCursor{}
	}
	outcome.dirty = next.Dirty
	outcome.remaining = max(outcome.total-int64(next.Offset), 0)
	if err := writeCursor(ctx, store, next); err != nil {
		return outcome, fmt.Errorf("write reconcile cursor: %w", err)
	}
	c.mainNext = next
	return outcome, nil
}

// evaluate gathers T's evidence, decides its row and records the outcome. It
// reports false, leaving T for the next cycle, when T's worst-case lookups
// no longer fit what is left of the budget. A T whose worst case exceeds the
// whole budget is counted too wide and left alone: never failed for it.
func (c *reconcileCycle) evaluate(ctx context.Context, it *reconcileItem, parents reconcileParents) bool {
	c.beginRow()
	switch {
	case !it.reorg && it.row.CreatedAt.After(c.now.Add(-c.r.cfg.MinAge)):
		c.counts.Young++
		return true
	case it.known == nil || it.tx == nil:
		c.decide(ctx, it, reconcileDecision{row: rowError})
		return true
	case isTerminalKnownStatus(it.known.Status):
		c.decide(ctx, it, reconcileDecision{row: rowTerminal})
		return true
	}
	proof, err := c.r.services.storedPath(ctx, it.hash, it.txid)
	if it.reorg && errors.Is(err, errProofRefused) {
		err = nil // the orphaned block's proof: no proof
	}
	if err != nil || proof != nil {
		it.proof = proof
		row := rowMined
		if err != nil {
			row = rowError
		}
		c.decide(ctx, it, reconcileDecision{row: row})
		return true
	}

	extra := 0
	if _, _, ok := sweepCoin(it); ok && !it.reorg {
		extra = 1 // the coin's fresh spend check before a re-post
	}
	decision, status := c.assess(ctx, it, parents, extra)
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
	c.decide(ctx, it, decision)
	return true
}

func reconcileOutpoint(input *transaction.TransactionInput) string {
	return fmt.Sprintf("%s_%d", input.SourceTXID.String(), input.SourceTxOutIndex)
}

func isTerminalKnownStatus(status wdk.ProvenTxReqStatus) bool {
	return status == wdk.ProvenTxStatusCompleted || status == wdk.ProvenTxStatusInvalid ||
		status == wdk.ProvenTxStatusDoubleSpend
}

// decide records T's row: verdicts are queued for applyVerdicts, the status
// answers of rows 2 to 4 go into the verdict cache, and the rest is counted.
// An error row, a waiting-shallow row and a row waiting on an unreadable
// record are unsettled for the pass.
func (c *reconcileCycle) decide(ctx context.Context, it *reconcileItem, decision reconcileDecision) {
	it.decision = decision
	c.r.logger.DebugContext(ctx, "wallet reconcile decision", "txid", it.txid, "row", rowNumber(decision.row))
	switch decision.row {
	case rowTerminal:
		c.counts.Terminal++
	case rowMined:
		c.r.cache.set(it.txid, wdk.ResultStatusForTxIDMined, c.r.services.depthAt(it.proof.BlockHeader.Height))
		c.queue(it)
	case rowSelf:
		c.counts.Self++
		c.r.cache.set(it.txid, wdk.ResultStatusForTxIDKnown, 0)
	case rowSeen:
		c.counts.Seen++
		c.r.cache.set(it.txid, wdk.ResultStatusForTxIDKnown, 0)
	case rowConflict, rowDeadAncestor:
		c.dead[it.txid] = DeadTxRecord{Root: decision.competing, Depth: decision.depth, Ancestor: decision.parent}
		if _, pendingParent := c.dead[decision.parent]; decision.parent != "" && pendingParent {
			it.after = decision.parent
		}
		c.queue(it)
	case rowShallow:
		c.counts.WaitingShallow++
		c.unsettle(it, false)
	case rowWaitingParent:
		if decision.recordFault {
			c.counts.Errors++
			c.unsettle(it, false)
			break
		}
		// Settled, like every row waiting on a wallet parent: a parent the
		// toolbox failed without a record is counted, and T is never failed
		// for it (R-G). The backfill may prove the parent dead later.
		c.counts.WaitingParent++
		if decision.failedParent {
			c.counts.WaitingFailedParent++
		}
	case rowMalleated:
		// Report-only (R-L): the conflict is T re-signed, so T's coins are
		// not gone. T is left alone and settled.
		c.counts.Malleated++
	case rowUnspent:
		if !it.reorg && c.sweep(ctx, it) {
			c.counts.Swept++
			c.queued++
		} else {
			c.counts.Unknown++
		}
	default:
		c.counts.Errors++
		if decision.contradiction {
			c.counts.Contradictions++
		}
		c.unsettle(it, c.ev.faults > c.rowFaults)
	}
}

func (c *reconcileCycle) queue(it *reconcileItem) {
	c.verdicts = append(c.verdicts, it)
	c.queued++
}

// beginRow starts the examination of the next row: its evidence faults and
// per-source marks are counted from here.
func (c *reconcileCycle) beginRow() {
	c.rowFaults = c.ev.faults
	c.ev.beginRow()
}

// unsettle records T as unsettled for the pass; upstream marks an upstream
// lookup fault as the cause, with the row's own per-source marks.
func (c *reconcileCycle) unsettle(it *reconcileItem, upstream bool) {
	row := unsettledRow{id: it.row.ID, upstream: upstream}
	if upstream {
		row.answered, row.faulted = c.ev.rowAnswered, c.ev.rowFaulted
	}
	c.unsettled = append(c.unsettled, row)
}

// lookupShort records a row that is not wide but needs more lookups than a
// whole cycle's budget (a budget below the minimum): counted, unsettled, and
// never stuck, so it keeps the wallet unsettled until the budget is raised.
func (c *reconcileCycle) lookupShort(it *reconcileItem) {
	c.counts.LookupShort++
	c.wait(it)
}

// conflictMoved records a CONFLICT-D whose conflict's block no longer held
// right before a write (reconcile_pin.go): counted, unsettled, and never
// stuck, since the chain moving or local headers lagging says nothing about
// the row; a later cycle decides again on fresh evidence.
func (c *reconcileCycle) conflictMoved(it *reconcileItem) {
	c.counts.ConflictMoved++
	c.wait(it)
}

// wait leaves a row unsettled for a cause that is the node's, not the row's,
// so it never counts toward stuck.
func (c *reconcileCycle) wait(it *reconcileItem) {
	c.unsettled = append(c.unsettled, unsettledRow{id: it.row.ID, waiting: true})
}

// rowNumber is the decision table's row number, for debug logs.
func rowNumber(row reconcileRow) int {
	switch row {
	case rowError:
		return 10
	case rowMalleated:
		return 12
	}
	return int(row)
}
