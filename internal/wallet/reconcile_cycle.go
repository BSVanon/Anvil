package wallet

import (
	"context"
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
	answers    int // usable upstream answers this cycle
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
	outcome, err := c.run(ctx)
	c.counts.Lookups = c.ev.used
	c.counts.ToolboxLines = r.lines.load() - lines
	outcome.counts = c.counts
	outcome.unsettled = c.unsettled
	outcome.answers = c.ev.answers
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
	return outcome, nil
}

// mapInput says where one input of T comes from. A completed wallet parent's
// output is a coin like any other, checked on chain. An output of a parent
// is dead only when the parent failed with this reconciler's dead record, or
// was decided dead earlier in this cycle. Any other wallet parent (pending,
// failed without a record, unsigned, aborted) is unresolved: T waits. A
// parent whose record could not be read is unresolved too, and marked so T
// counts as an error.
func (c *reconcileCycle) mapInput(source string, parents reconcileParents) inputEvidence {
	parent := parents.rows[source]
	if parent == nil {
		return inputEvidence{kind: inputExternal}
	}
	if parent.Status == wdk.TxStatusCompleted {
		return inputEvidence{kind: inputExternal, walletCoin: true}
	}
	if record, ok := c.dead[source]; ok {
		return inputEvidence{kind: inputDeadParent, competing: record.Root, depth: record.Depth, parent: source}
	}
	if parents.unreadable[source] {
		return inputEvidence{kind: inputPendingParent, recordFault: true}
	}
	if record := parents.records[source]; record != nil && parent.Status == wdk.TxStatusFailed {
		return inputEvidence{kind: inputDeadParent, competing: record.Root, depth: record.Depth, parent: source}
	}
	return inputEvidence{kind: inputPendingParent}
}

// evaluate gathers T's evidence, decides its row and records the outcome. It
// reports false, leaving T for the next cycle, when T's worst-case lookups
// no longer fit what is left of the budget. A T whose worst case exceeds the
// whole budget is counted too wide and left alone: never failed for it.
func (c *reconcileCycle) evaluate(ctx context.Context, it *reconcileItem, parents reconcileParents) bool {
	c.rowFaults = c.ev.faults
	switch {
	case it.row.CreatedAt.After(c.now.Add(-c.r.cfg.MinAge)):
		c.counts.Young++
		return true
	case it.known == nil || it.tx == nil:
		c.decide(ctx, it, reconcileDecision{row: rowError})
		return true
	case isTerminalKnownStatus(it.known.Status):
		c.decide(ctx, it, reconcileDecision{row: rowTerminal})
		return true
	}
	if proof, err := c.r.services.storedPath(ctx, it.hash, it.txid); err != nil || proof != nil {
		it.proof = proof
		row := rowMined
		if err != nil {
			row = rowError
		}
		c.decide(ctx, it, reconcileDecision{row: row})
		return true
	}

	inputs := make([]inputEvidence, len(it.tx.Inputs))
	var external, dead, pending, unreadable bool
	need := 2 // the probe, and a proof fetch when a source names a block
	counted := make(map[string]bool)
	for i, input := range it.tx.Inputs {
		if input.SourceTXID == nil {
			inputs[i] = inputEvidence{kind: inputExternal, spend: spendError}
			continue
		}
		inputs[i] = c.mapInput(input.SourceTXID.String(), parents)
		switch inputs[i].kind {
		case inputDeadParent:
			dead = true
		case inputPendingParent:
			pending = true
			unreadable = unreadable || inputs[i].recordFault
		default:
			external = true
			if outpoint := reconcileOutpoint(input); !c.ev.outpointCached(outpoint) && !counted[outpoint] {
				counted[outpoint] = true
				need += 2 // the spend check, and the conflicting tx's proof
			}
		}
	}
	if unreadable {
		// A parent's record is unreadable: T cannot be resolved, and waits.
		c.decide(ctx, it, reconcileDecision{row: rowWaitingParent, recordFault: true})
		return true
	}
	if pending && !external && !dead {
		// Only a sighting could change the row, and both rows leave T alone.
		c.decide(ctx, it, reconcileDecision{row: rowWaitingParent})
		return true
	}
	if _, _, ok := sweepCoin(it); ok {
		need++ // the coin's fresh spend check before a re-post
	}
	if need > c.r.cfg.Lookups {
		c.counts.TooWide++
		c.unsettle(it, false)
		return true
	}
	if need > c.ev.remaining {
		return false
	}

	proof, seen, fault := c.ev.probe(ctx, it.hash, it.txid)
	if proof != nil {
		it.proof = proof
		c.decide(ctx, it, reconcileDecision{row: rowMined})
		return true
	}
	if fault {
		c.decide(ctx, it, reconcileDecision{row: rowError})
		return true
	}
	for i, input := range it.tx.Inputs {
		if inputs[i].kind != inputExternal || input.SourceTXID == nil {
			continue
		}
		checked := c.ev.classifyExternal(ctx, reconcileOutpoint(input), it.txid)
		checked.walletCoin = inputs[i].walletCoin
		inputs[i] = checked
	}
	c.decide(ctx, it, decideReconcile(txEvidence{seen: seen, inputs: inputs}))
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
		c.counts.WaitingParent++
	case rowUnspent:
		if c.sweep(ctx, it) {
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

// unsettle records T as unsettled for the pass; upstream marks an upstream
// lookup fault as the cause.
func (c *reconcileCycle) unsettle(it *reconcileItem, upstream bool) {
	c.unsettled = append(c.unsettled, unsettledRow{id: it.row.ID, upstream: upstream})
}

// rowNumber is the decision table's row number, for debug logs.
func rowNumber(row reconcileRow) int {
	if row == rowError {
		return 10
	}
	return int(row)
}
