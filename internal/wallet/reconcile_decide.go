package wallet

import (
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// The wallet reconciler checks the wallet's pending transactions against the
// chain (reconcile_loop.go runs it). This file is its decision table: a pure
// function from the evidence gathered about one pending transaction T to one
// row of the table, each row naming what the reconciler does with T.
//
// Only two rows change T. Row 2 completes T with a proof checked against this
// node's headers. Rows 5 and 6 fail T, and only on proof that T can never be
// mined: one of its inputs is spent on chain, script-checked, by a different
// transaction mined at least the conflict depth deep (CONFLICT-D), or T spends
// an output of a transaction this reconciler already proved dead
// (DEAD-ANCESTOR). Every other row leaves T as it is. A CONFLICT-D whose
// conflicting transaction is T's own malleated twin (row 12) is no proof of
// death: T is left alone and counted.
type reconcileRow int

const (
	rowError         reconcileRow = iota // 10: a fault, a disagreement or a contradiction
	rowTerminal                          // 1: the toolbox already holds a final status
	rowMined                             // 2: a header-checked proof: complete T
	rowSelf                              // 3: an input is spent on chain by T itself
	rowSeen                              // 4: a source sees T in a mempool or a block
	rowConflict                          // 5: CONFLICT-D: fail T
	rowDeadAncestor                      // 6: DEAD-ANCESTOR: fail T
	rowShallow                           // 7: a conflict, not yet deep enough
	rowWaitingParent                     // 8: a wallet parent is still unresolved
	rowUnspent                           // 9: every input verified unspent; nobody sees T
	rowMalleated                         // 12: the conflict is T's malleated twin: report-only
)

// seenClass is what the status probe says about T.
type seenClass int

const (
	seenUnclear       seenClass = iota // a source failed or gave an unrecognised answer: a fault
	seenNo                             // positively in no mempool and no main-chain block
	seenYes                            // in a mempool, or mined
	seenMinedUnproven                  // claimed mined, but no proof checks: a fault
)

// ARC statuses that put T in a mempool. The toolbox's own sighting set is
// SEEN_ON_NETWORK, SEEN_MULTIPLE_NODES, SEEN_ON_MULTIPLE_NODES and
// STUMP_PROCESSING; ACCEPTED_BY_NETWORK is a mempool acceptance too. The
// wallet services (services_status_probe.go) call ACCEPTED_BY_NETWORK
// unsettled; here a sighting only ever stops a failure, so it counts.
var reconcileSeenStatuses = map[string]bool{
	"SEEN_ON_NETWORK":        true,
	"SEEN_MULTIPLE_NODES":    true,
	"SEEN_ON_MULTIPLE_NODES": true,
	"ACCEPTED_BY_NETWORK":    true,
	"STUMP_PROCESSING":       true,
}

// ARC statuses that claim a block on the main chain.
var reconcileMinedStatuses = map[string]bool{
	"MINED":     true,
	"IMMUTABLE": true,
	"CONFIRMED": true,
}

// ARC statuses that are not a sighting. A rejection, an unknown, a
// double-spend report, an orphan mempool or a stale block says T is in no
// mempool and no main-chain block. A broadcaster's own lifecycle states
// (queued, received, stored, announced, requested, sent, retrying) say only
// that the broadcaster holds T: the toolbox reposts every waiting
// transaction to the broadcaster, so a transaction that can never be mined
// still reads as received or stored.
//
// The wallet services answer most of these as unsettled, because there a
// wrong "unknown" can fail a transaction. Here no status alone fails
// anything: a failure needs CONFLICT-D or DEAD-ANCESTOR as well, proof that
// T can never be mined. Reading these as faults would leave every such
// transaction pending for good.
var reconcileUnseenStatuses = map[string]bool{
	"REJECTED":               true,
	"UNKNOWN":                true,
	"DOUBLE_SPEND_ATTEMPTED": true,
	"SEEN_IN_ORPHAN_MEMPOOL": true,
	"MINED_IN_STALE_BLOCK":   true,
	"QUEUED":                 true,
	"RECEIVED":               true,
	"STORED":                 true,
	"ANNOUNCED_TO_NETWORK":   true,
	"REQUESTED_BY_NETWORK":   true,
	"SENT_TO_NETWORK":        true,
	"PENDING_RETRY":          true,
}

// classifySeen reads one source's answer, given that no proof for T checked
// against this node's headers. A claim that T is mined is then a fault, not a
// sighting and not an absence: the reconciler neither completes nor fails T.
// The one exception is MINED_IN_STALE_BLOCK, which names a block off the main
// chain. Any other answer naming a block, without a proof, is a fault too.
func classifySeen(answer spv.TxSourceAnswer) seenClass {
	switch {
	case answer.Err != nil:
		return seenUnclear
	case !answer.Found:
		return seenNo
	case answer.Source == spv.BEEFSourceWoC:
		// WhatsOnChain serves mempool and mined transactions only.
		if answer.Mined || answer.BlockEvidence {
			return seenMinedUnproven
		}
		return seenYes
	case answer.Source != spv.BEEFSourceARC:
		return seenUnclear
	case answer.Status == "MINED_IN_STALE_BLOCK":
		return seenNo
	case answer.Mined || reconcileMinedStatuses[answer.Status]:
		return seenMinedUnproven
	case reconcileSeenStatuses[answer.Status]:
		return seenYes
	case answer.BlockEvidence:
		return seenMinedUnproven
	case reconcileUnseenStatuses[answer.Status]:
		return seenNo
	default:
		return seenUnclear
	}
}

// combineSeen reads every source's answer together. One sighting is enough
// to leave T alone. Short of a sighting, a mined claim without a proof or a
// fault from any source is a fault. T is unseen only when every source
// answered and none sees it; no answer at all is a fault.
func combineSeen(answers []spv.TxSourceAnswer) seenClass {
	if len(answers) == 0 {
		return seenUnclear
	}
	result := seenNo
	for _, answer := range answers {
		switch classifySeen(answer) {
		case seenYes:
			return seenYes
		case seenMinedUnproven:
			result = seenMinedUnproven
		case seenUnclear:
			if result == seenNo {
				result = seenUnclear
			}
		}
	}
	return result
}

// namesBlock reports whether a source names a block for T, so a proof is
// worth fetching.
func namesBlock(answers []spv.TxSourceAnswer) bool {
	for _, answer := range answers {
		if answer.Err == nil && answer.Found && (answer.Mined || answer.BlockEvidence) {
			return true
		}
	}
	return false
}

// inputKind is where one of T's inputs comes from.
type inputKind int

const (
	inputExternal      inputKind = iota // a coin not from a pending wallet tx: spend-checked
	inputDeadParent                     // an output of a wallet tx proven dead
	inputPendingParent                  // an output of a wallet tx still unresolved
)

// spendClass is the spend check of one external input.
type spendClass int

const (
	spendError    spendClass = iota // a fault, an unknown or an unchecked input
	spendUnspent                    // verified unspent by agreeing providers
	spendSelf                       // spent on chain by T itself
	spendShallow                    // spent by another tx, unmined or shallower than the depth
	spendConflict                   // spent by another tx mined at least the depth deep
)

// inputEvidence is what the reconciler learned about one of T's inputs.
type inputEvidence struct {
	kind  inputKind
	spend spendClass // for an external input
	// competing is the conflicting txid: X for a conflict, the dead parent's
	// root conflict for a dead parent. depth is X's confirmation count.
	competing string
	depth     int
	parent    string // the dead parent's txid
	// walletCoin marks an external input that is an output of a completed
	// wallet tx: if T dies and the coin is verified unspent, it is stranded.
	walletCoin bool
	// recordFault marks a pending parent whose dead record is unreadable.
	recordFault bool
	// failedParent marks an unresolved parent the toolbox failed by itself,
	// with no dead record: T waits on it and is never failed for it.
	failedParent bool
	// pin is a dead parent's root conflict pin; pinMoved marks a parent whose
	// record's pin no longer holds, unresolved this cycle (reconcile_pin.go).
	pin      conflictPin
	pinMoved bool
	// outpoint is the external input's outpoint ("txid_vout").
	outpoint string
}

// txEvidence is everything the reconciler learned about T.
type txEvidence struct {
	terminal   bool
	proven     bool
	probeFault bool
	seen       seenClass
	inputs     []inputEvidence
}

// reconcileDecision is the row for T, with what a failure verdict carries.
type reconcileDecision struct {
	row           reconcileRow
	contradiction bool
	competing     string
	depth         int
	parent        string
	stranded      int
	strandedAt    []string    // the stranded inputs' outpoints (row 11)
	recordFault   bool        // row 8 because a parent's dead record is unreadable: an error
	failedParent  bool        // row 8 on a parent the toolbox failed without a dead record
	pinMoved      bool        // row 8 on a parent whose record's pin no longer holds
	pin           conflictPin // rows 5 and 6: the root conflict's block (reconcile_pin.go)
}

// decideReconcile maps T's evidence to its row. The first rule that holds
// wins:
//
//  1. a final toolbox status, row 1; a checked proof, row 2;
//  2. a contradiction, row 10: T is seen, or one of its inputs is spent by T
//     itself, while another input says T can never be mined (CONFLICT-D or a
//     dead parent). One of the two pieces of evidence is wrong, and nothing
//     says which, so T is left alone and the contradiction is counted;
//  3. an input spent by T itself, row 3; a sighting, row 4;
//  4. any evidence fault, row 10. A fault blocks a failure even when another
//     input proves a conflict: a failure needs the whole picture;
//  5. CONFLICT-D, row 5; a dead parent, row 6; a shallow conflict, row 7; an
//     unresolved wallet parent, row 8; every input verified unspent, row 9.
func decideReconcile(ev txEvidence) reconcileDecision {
	if ev.terminal {
		return reconcileDecision{row: rowTerminal}
	}
	if ev.proven {
		return reconcileDecision{row: rowMined}
	}
	var self, fault, shallow, pending, failedParent, pinMoved bool
	var conflict, dead *inputEvidence
	unspent := 0
	for i := range ev.inputs {
		input := &ev.inputs[i]
		switch input.kind {
		case inputDeadParent:
			if dead == nil {
				dead = input
			}
			continue
		case inputPendingParent:
			pending = true
			failedParent = failedParent || input.failedParent
			pinMoved = pinMoved || input.pinMoved
			continue
		}
		switch input.spend {
		case spendSelf:
			self = true
		case spendConflict:
			if conflict == nil {
				conflict = input
			}
		case spendShallow:
			shallow = true
		case spendUnspent:
			unspent++
		default:
			fault = true
		}
	}
	seen := ev.seen == seenYes
	fault = fault || ev.probeFault || ev.seen == seenUnclear || ev.seen == seenMinedUnproven

	switch {
	case (seen || self) && (conflict != nil || dead != nil):
		return reconcileDecision{row: rowError, contradiction: true}
	case self:
		return reconcileDecision{row: rowSelf}
	case seen:
		return reconcileDecision{row: rowSeen}
	case fault:
		return reconcileDecision{row: rowError}
	case conflict != nil:
		return reconcileDecision{row: rowConflict, competing: conflict.competing, depth: conflict.depth,
			stranded: strandedInputs(ev.inputs), strandedAt: strandedOutpoints(ev.inputs)}
	case dead != nil:
		return reconcileDecision{row: rowDeadAncestor, competing: dead.competing, depth: dead.depth, parent: dead.parent,
			pin: dead.pin, stranded: strandedInputs(ev.inputs), strandedAt: strandedOutpoints(ev.inputs)}
	case shallow:
		return reconcileDecision{row: rowShallow}
	case pending:
		return reconcileDecision{row: rowWaitingParent, failedParent: failedParent, pinMoved: pinMoved}
	case len(ev.inputs) > 0 && unspent == len(ev.inputs):
		return reconcileDecision{row: rowUnspent}
	default:
		return reconcileDecision{row: rowError}
	}
}

// strandedInputs counts, for a T about to fail, its inputs that are coins of
// completed wallet transactions verified unspent on chain (row 11). The
// failure keeps them claimed by T, so nothing will spend them: they are
// reported, never changed here.
func strandedInputs(inputs []inputEvidence) int {
	stranded := 0
	for _, input := range inputs {
		if input.kind == inputExternal && input.walletCoin && input.spend == spendUnspent {
			stranded++
		}
	}
	return stranded
}

// strandedOutpoints names the inputs strandedInputs counts, so the stranded
// gauge counts each coin once however many cycles see it
// (reconcile_stranded.go).
func strandedOutpoints(inputs []inputEvidence) []string {
	var outpoints []string
	for _, input := range inputs {
		if input.kind == inputExternal && input.walletCoin && input.spend == spendUnspent && input.outpoint != "" {
			outpoints = append(outpoints, input.outpoint)
		}
	}
	return outpoints
}

// malleatedTwin reports whether x is t re-signed (R-L): the same input
// outpoints, as a set of the same size, and the same outputs, script and
// satoshis, in the same order. A twin mined in t's place carries t's outputs
// under its own txid, so a conflict with it is no proof that t's coins are
// gone: t is not failed and its outputs are not relinquished.
func malleatedTwin(t, x *transaction.Transaction) bool {
	if t == nil || x == nil || len(t.Inputs) != len(x.Inputs) || len(t.Outputs) != len(x.Outputs) {
		return false
	}
	spends := make(map[string]int, len(t.Inputs))
	for _, input := range t.Inputs {
		if input.SourceTXID == nil {
			return false
		}
		spends[reconcileOutpoint(input)]++
	}
	for _, input := range x.Inputs {
		if input.SourceTXID == nil || spends[reconcileOutpoint(input)] == 0 {
			return false
		}
		spends[reconcileOutpoint(input)]--
	}
	for i, out := range t.Outputs {
		other := x.Outputs[i]
		if out == nil || other == nil || out.Satoshis != other.Satoshis ||
			out.LockingScript == nil || other.LockingScript == nil ||
			string(*out.LockingScript) != string(*other.LockingScript) {
			return false
		}
	}
	return true
}
