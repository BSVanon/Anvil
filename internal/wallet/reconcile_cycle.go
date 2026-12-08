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
}

// reconcileCycle is the state of one cycle: one page of the pending scope.
type reconcileCycle struct {
	r        *Reconciler
	ev       *reconcileEvidence
	now      time.Time
	counts   ReconcileCounts
	dead     map[string]DeadTxRecord // decided dead this cycle, failure not yet applied
	verdicts []*reconcileItem        // rows 2, 5 and 6, in page order
	queued   int                     // toolbox verdicts and rebroadcasts this cycle
	left     int                     // examined rows whose verdict moved them out of scope
}

// cycleOutcome is what one cycle reports to the loop.
type cycleOutcome struct {
	counts     ReconcileCounts
	ended      bool  // a full pass ended during this cycle
	endedDirty bool  // the pass that ended failed a transaction
	dirty      bool  // the pass now running has failed a transaction
	remaining  int64 // pending rows from the new cursor to the end of the scope
	total      int64 // pending rows after this cycle's verdicts
}

// runCycle reads one page of pending wallet transactions from the cursor,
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
	return outcome, err
}

func (c *reconcileCycle) run(ctx context.Context) (cycleOutcome, error) {
	var outcome cycleOutcome
	store := c.r.store
	cursor, err := readCursor(ctx, store)
	if err != nil {
		return outcome, fmt.Errorf("read reconcile cursor: %w", err)
	}
	total, err := store.PendingCount(ctx)
	if err != nil {
		return outcome, fmt.Errorf("count pending wallet transactions: %w", err)
	}
	if int64(cursor.Offset) >= total && cursor.Offset > 0 {
		outcome.ended, outcome.endedDirty = true, cursor.Dirty
		cursor = reconcileCursor{}
	}
	page, err := store.PendingPage(ctx, cursor.Offset, c.r.cfg.Batch)
	if err != nil {
		return outcome, fmt.Errorf("read pending wallet transactions: %w", err)
	}
	items, parents, records, err := c.load(ctx, page)
	if err != nil {
		return outcome, err
	}

	examined := 0
	for _, it := range items {
		if err := ctx.Err(); err != nil {
			return outcome, err
		}
		if c.queued >= c.r.cfg.Verdicts || !c.evaluate(ctx, it, parents, records) {
			break
		}
		examined++
	}
	c.counts.Examined = examined

	dirty := cursor.Dirty
	if len(c.dead) > 0 && !dirty {
		// Recorded before the first failure, so a crash cannot leave a pass
		// that failed a transaction looking clean.
		if err := writeCursor(ctx, store, reconcileCursor{Offset: cursor.Offset, Dirty: true}); err != nil {
			return outcome, fmt.Errorf("write reconcile cursor: %w", err)
		}
		dirty = true
	}
	c.applyVerdicts(ctx)

	next := reconcileCursor{Offset: max(cursor.Offset+examined-c.left, 0), Dirty: dirty}
	outcome.total = max(total-int64(c.left), 0)
	if examined == len(page) && (len(page) < c.r.cfg.Batch || int64(cursor.Offset+len(page)) >= total) {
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

// load reads, for a page, each T's known-transaction row and raw transaction,
// the wallet rows of every parent its inputs spend, and the dead records of
// parents that are pending or failed. Large blobs are dropped as soon as the
// raw transaction is parsed, except for the sweeps a rebroadcast may need.
func (c *reconcileCycle) load(ctx context.Context, page []*entity.Transaction) ([]*reconcileItem, map[string]*entity.Transaction, map[string]*DeadTxRecord, error) {
	store := c.r.store
	items := make([]*reconcileItem, 0, len(page))
	txids := make([]string, 0, len(page))
	for _, row := range page {
		it := &reconcileItem{row: row}
		if row.TxID != nil {
			if hash, key, err := walletTxID(*row.TxID); err == nil {
				it.hash, it.txid = hash, key
				txids = append(txids, *row.TxID)
			}
		}
		items = append(items, it)
	}
	known, err := store.KnownTxs(ctx, txids)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("read known transactions: %w", err)
	}
	var parentIDs []string
	seenParent := make(map[string]bool)
	for _, it := range items {
		if it.row.TxID != nil {
			it.known = known[*it.row.TxID]
		}
		if it.known != nil && it.hash != nil && len(it.known.RawTx) > 0 {
			if tx, err := transaction.NewTransactionFromBytes(it.known.RawTx); err == nil && tx.TxID().Equal(*it.hash) {
				it.tx = tx
			}
		}
		if !hasLabel(it.row.Labels, sweepLabel) {
			it.row.InputBEEF = nil
			if it.known != nil {
				it.known.InputBEEF = nil
			}
		}
		if it.tx == nil {
			continue
		}
		for _, input := range it.tx.Inputs {
			if input.SourceTXID == nil {
				continue
			}
			if parent := input.SourceTXID.String(); !seenParent[parent] {
				seenParent[parent] = true
				parentIDs = append(parentIDs, parent)
			}
		}
	}
	parents, err := store.WalletTxs(ctx, parentIDs)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("read wallet parents: %w", err)
	}
	records := make(map[string]*DeadTxRecord)
	for txid, parent := range parents {
		if parent.Status != wdk.TxStatusFailed && !inReconcileScope(parent.Status) {
			continue
		}
		record, err := readDeadRecord(ctx, store, txid)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("read dead-transaction record: %w", err)
		}
		if record != nil {
			records[txid] = record
		}
	}
	return items, parents, records, nil
}

func hasLabel(labels []string, label string) bool {
	for _, have := range labels {
		if have == label {
			return true
		}
	}
	return false
}

// mapInput says where one input of T comes from. A completed wallet parent's
// output is a coin like any other, checked on chain. An output of a parent
// is dead only when the parent failed with this reconciler's dead record, or
// was decided dead earlier in this cycle. Any other wallet parent (pending,
// failed without a record, unsigned, aborted) is unresolved: T waits.
func (c *reconcileCycle) mapInput(source string, parents map[string]*entity.Transaction, records map[string]*DeadTxRecord) inputEvidence {
	parent := parents[source]
	if parent == nil {
		return inputEvidence{kind: inputExternal}
	}
	if parent.Status == wdk.TxStatusCompleted {
		return inputEvidence{kind: inputExternal, walletCoin: true}
	}
	if record, ok := c.dead[source]; ok {
		return inputEvidence{kind: inputDeadParent, competing: record.Root, depth: record.Depth, parent: source}
	}
	if record := records[source]; record != nil && parent.Status == wdk.TxStatusFailed {
		return inputEvidence{kind: inputDeadParent, competing: record.Root, depth: record.Depth, parent: source}
	}
	return inputEvidence{kind: inputPendingParent}
}

// evaluate gathers T's evidence, decides its row and records the outcome. It
// reports false, leaving T for the next cycle, when T's worst-case lookups
// no longer fit the budget and earlier transactions already spent some.
func (c *reconcileCycle) evaluate(ctx context.Context, it *reconcileItem, parents map[string]*entity.Transaction, records map[string]*DeadTxRecord) bool {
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
	var external, dead, pending bool
	need := 2 // the probe, and a proof fetch when a source names a block
	counted := make(map[string]bool)
	for i, input := range it.tx.Inputs {
		if input.SourceTXID == nil {
			inputs[i] = inputEvidence{kind: inputExternal, spend: spendError}
			continue
		}
		inputs[i] = c.mapInput(input.SourceTXID.String(), parents, records)
		switch inputs[i].kind {
		case inputDeadParent:
			dead = true
		case inputPendingParent:
			pending = true
		default:
			external = true
			if outpoint := reconcileOutpoint(input); !c.ev.outpointCached(outpoint) && !counted[outpoint] {
				counted[outpoint] = true
				need += 2 // the spend check, and the conflicting tx's proof
			}
		}
	}
	if pending && !external && !dead {
		// Only a sighting could change the row, and both rows leave T alone.
		c.decide(ctx, it, reconcileDecision{row: rowWaitingParent})
		return true
	}
	if need > c.ev.remaining && c.ev.used > 0 {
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
	case rowWaitingParent:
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
	}
}

func (c *reconcileCycle) queue(it *reconcileItem) {
	c.verdicts = append(c.verdicts, it)
	c.queued++
}

// rowNumber is the decision table's row number, for debug logs.
func rowNumber(row reconcileRow) int {
	if row == rowError {
		return 10
	}
	return int(row)
}
