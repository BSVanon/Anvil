package wallet

import (
	"context"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// assessStatus is whether assess decided T's row.
type assessStatus int

const (
	assessDecided    assessStatus = iota
	assessTooWide                 // T's inputs are too many for a whole cycle's lookup budget
	assessOverBudget              // T's worst case exceeds what is left of this cycle's budget
	assessShort                   // a whole cycle's budget cannot examine even one input of T
)

// mapInput says where one input of T comes from. A completed wallet parent's
// output is a coin like any other, checked on chain. An output of a parent
// is dead only when the parent failed with this reconciler's dead record, or
// was decided dead earlier in this cycle. Any other wallet parent (pending,
// failed without a record, unsigned, aborted) is unresolved: T waits. A
// parent the toolbox failed by itself, with no record, is marked so: T waits
// on it and is never failed for it (R-G). A parent whose record could not be
// read is unresolved too, and marked so T counts as an error. A parent whose
// record's root conflict pin no longer holds is unresolved this cycle
// (deadParent).
func (c *reconcileCycle) mapInput(source string, parents reconcileParents) inputEvidence {
	parent := parents.rows[source]
	if parent == nil {
		return inputEvidence{kind: inputExternal}
	}
	if parent.Status == wdk.TxStatusCompleted {
		return inputEvidence{kind: inputExternal, walletCoin: true}
	}
	if record, ok := c.dead[source]; ok {
		return c.deadParent(source, record)
	}
	if parents.unreadable[source] {
		return inputEvidence{kind: inputPendingParent, recordFault: true}
	}
	if record := parents.records[source]; record != nil && parent.Status == wdk.TxStatusFailed {
		return c.deadParent(source, *record)
	}
	return inputEvidence{kind: inputPendingParent, failedParent: parent.Status == wdk.TxStatusFailed}
}

// deadParent is an output of a parent with a dead record, dead while the
// record's root conflict pin holds (reconcile_pin.go). Otherwise, or with no
// pin, the parent is unresolved for this cycle: T waits on it, counted
// conflict_moved, and is never failed for it.
func (c *reconcileCycle) deadParent(source string, record DeadTxRecord) inputEvidence {
	if !c.conflictHolds(record.rootPin()) {
		return inputEvidence{kind: inputPendingParent, pinMoved: true}
	}
	return inputEvidence{kind: inputDeadParent, competing: record.Root, depth: record.Depth, parent: source,
		pin: record.rootPin()}
}

// assess gathers T's input and sighting evidence and decides its row, for
// the pending pass and the failed-transaction backfill alike. extra is the
// lookups the caller may spend on T after the decision. It does not decide
// when T's worst-case lookups exceed the whole budget (too wide: T is left
// alone) or what is left of it (T waits for the next cycle). It records the
// probe's sighting class in it.seen and a mined proof in it.proof.
//
// A CONFLICT-D is checked against T's malleated twin (R-L) before it is
// returned: a conflicting transaction that spends T's inputs and pays T's
// outputs is T re-signed, row 12, and one whose transaction cannot be read
// is an error. Neither is a failure.
func (c *reconcileCycle) assess(ctx context.Context, it *reconcileItem, parents reconcileParents, extra int) (reconcileDecision, assessStatus) {
	inputs := make([]inputEvidence, len(it.tx.Inputs))
	var external, dead, pending, unreadable, failedParent, pinMoved bool
	need := 2 + extra // the probe, and a proof fetch when a source names a block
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
			failedParent = failedParent || inputs[i].failedParent
			pinMoved = pinMoved || inputs[i].pinMoved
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
		return reconcileDecision{row: rowWaitingParent, recordFault: true}, assessDecided
	}
	if pending && !external && !dead {
		// Only a sighting could change the row, and both rows leave T alone.
		return reconcileDecision{row: rowWaitingParent, failedParent: failedParent, pinMoved: pinMoved}, assessDecided
	}
	if need > c.r.cfg.Lookups {
		// Wide only when the budget would examine T with a single external
		// input: otherwise the budget is short (below the minimum), not T.
		if narrow := 2 + extra + 2*min(len(counted), 1); narrow > c.r.cfg.Lookups {
			return reconcileDecision{}, assessShort
		}
		return reconcileDecision{}, assessTooWide
	}
	if need > c.ev.remaining {
		return reconcileDecision{}, assessOverBudget
	}

	proof, seen, fault := c.ev.probe(ctx, it.hash, it.txid)
	it.seen = seen
	if proof != nil {
		it.proof = proof
		return reconcileDecision{row: rowMined}, assessDecided
	}
	if fault {
		return reconcileDecision{row: rowError}, assessDecided
	}
	for i, input := range it.tx.Inputs {
		if inputs[i].kind != inputExternal || input.SourceTXID == nil {
			continue
		}
		outpoint := reconcileOutpoint(input)
		checked := c.ev.classifyExternal(ctx, outpoint, it.txid)
		checked.walletCoin = inputs[i].walletCoin
		checked.outpoint = outpoint
		inputs[i] = checked
	}
	decision := decideReconcile(txEvidence{seen: seen, inputs: inputs})
	if decision.row == rowConflict {
		decision = c.twinCheck(it, decision)
	}
	return decision, assessDecided
}

// twinCheck compares a CONFLICT-D's conflicting transaction X, read from
// its checked proof, with T. X that cannot be read is an error; X that is
// T's malleated twin is row 12. Otherwise the conflict stands.
func (c *reconcileCycle) twinCheck(it *reconcileItem, decision reconcileDecision) reconcileDecision {
	facts, ok := c.ev.conflicts[decision.competing]
	switch {
	case !ok || facts.fault || facts.tx == nil:
		return reconcileDecision{row: rowError}
	case malleatedTwin(it.tx, facts.tx):
		return reconcileDecision{row: rowMalleated, competing: decision.competing, depth: decision.depth}
	}
	decision.pin = facts.pin
	return decision
}
