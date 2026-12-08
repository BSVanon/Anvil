package wallet

import (
	"errors"
	"testing"

	"github.com/BSVanon/Anvil/internal/spv"
)

func extInput(spend spendClass) inputEvidence {
	return inputEvidence{kind: inputExternal, spend: spend}
}

func conflictInput(x string, depth int) inputEvidence {
	return inputEvidence{kind: inputExternal, spend: spendConflict, competing: x, depth: depth}
}

func deadParentInput(root, parent string) inputEvidence {
	return inputEvidence{kind: inputDeadParent, competing: root, depth: 9, parent: parent}
}

// TestDecideReconcileRows pins each row of the decision table (§4 rows 1-11).
func TestDecideReconcileRows(t *testing.T) {
	pending := inputEvidence{kind: inputPendingParent}
	cases := []struct {
		name string
		ev   txEvidence
		want reconcileRow
	}{
		{"row1 terminal", txEvidence{terminal: true, inputs: []inputEvidence{conflictInput("x", 9)}}, rowTerminal},
		{"row2 proven", txEvidence{proven: true, inputs: []inputEvidence{conflictInput("x", 9)}}, rowMined},
		{"row3 self", txEvidence{seen: seenNo, inputs: []inputEvidence{extInput(spendSelf)}}, rowSelf},
		{"row3 self beats a fault elsewhere", txEvidence{seen: seenUnclear, inputs: []inputEvidence{extInput(spendSelf), extInput(spendError)}}, rowSelf},
		{"row4 seen", txEvidence{seen: seenYes, inputs: []inputEvidence{extInput(spendUnspent)}}, rowSeen},
		{"row4 seen beats a spend fault", txEvidence{seen: seenYes, inputs: []inputEvidence{extInput(spendError)}}, rowSeen},
		{"row5 conflict", txEvidence{seen: seenNo, inputs: []inputEvidence{conflictInput("x", 6), extInput(spendUnspent)}}, rowConflict},
		{"row6 dead ancestor", txEvidence{seen: seenNo, inputs: []inputEvidence{deadParentInput("x", "p")}}, rowDeadAncestor},
		{"row5 beats row6", txEvidence{seen: seenNo, inputs: []inputEvidence{deadParentInput("x", "p"), conflictInput("y", 6)}}, rowConflict},
		{"row7 shallow", txEvidence{seen: seenNo, inputs: []inputEvidence{extInput(spendShallow)}}, rowShallow},
		{"row8 pending parent", txEvidence{seen: seenNo, inputs: []inputEvidence{pending, extInput(spendUnspent)}}, rowWaitingParent},
		{"row9 unspent", txEvidence{seen: seenNo, inputs: []inputEvidence{extInput(spendUnspent), extInput(spendUnspent)}}, rowUnspent},
		{"row10 spend unknown blocks a conflict", txEvidence{seen: seenNo, inputs: []inputEvidence{conflictInput("x", 9), extInput(spendError)}}, rowError},
		{"row10 probe fault blocks a conflict", txEvidence{seen: seenUnclear, inputs: []inputEvidence{conflictInput("x", 9)}}, rowError},
		{"row10 mined claim without proof blocks a conflict", txEvidence{seen: seenMinedUnproven, inputs: []inputEvidence{conflictInput("x", 9)}}, rowError},
		{"row10 probe fault flag", txEvidence{seen: seenNo, probeFault: true, inputs: []inputEvidence{conflictInput("x", 9)}}, rowError},
		{"row10 no inputs", txEvidence{seen: seenNo}, rowError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := decideReconcile(tc.ev)
			if got.row != tc.want {
				t.Fatalf("row = %d, want %d", rowNumber(got.row), rowNumber(tc.want))
			}
		})
	}
}

// TestDecideReconcileContradictions pins the rule that a sighting, or an
// input spent by T itself, next to proof that T can never be mined is a
// contradiction: row 10, counted, T left alone.
func TestDecideReconcileContradictions(t *testing.T) {
	cases := []struct {
		name string
		ev   txEvidence
	}{
		{"seen and CONFLICT-D", txEvidence{seen: seenYes, inputs: []inputEvidence{conflictInput("x", 6)}}},
		{"seen and dead parent", txEvidence{seen: seenYes, inputs: []inputEvidence{deadParentInput("x", "p")}}},
		{"self and CONFLICT-D", txEvidence{seen: seenNo, inputs: []inputEvidence{extInput(spendSelf), conflictInput("x", 6)}}},
		{"self and dead parent", txEvidence{seen: seenNo, inputs: []inputEvidence{extInput(spendSelf), deadParentInput("x", "p")}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := decideReconcile(tc.ev)
			if got.row != rowError || !got.contradiction {
				t.Fatalf("decision = %+v, want a counted contradiction", got)
			}
		})
	}
}

func TestDecideReconcileCarriesVerdictFields(t *testing.T) {
	wallet := inputEvidence{kind: inputExternal, spend: spendUnspent, walletCoin: true}
	got := decideReconcile(txEvidence{seen: seenNo, inputs: []inputEvidence{conflictInput("x", 7), wallet}})
	if got.row != rowConflict || got.competing != "x" || got.depth != 7 || got.stranded != 1 {
		t.Fatalf("conflict decision = %+v", got)
	}
	got = decideReconcile(txEvidence{seen: seenNo, inputs: []inputEvidence{deadParentInput("root", "parent")}})
	if got.row != rowDeadAncestor || got.competing != "root" || got.parent != "parent" || got.depth != 9 {
		t.Fatalf("dead-ancestor decision = %+v", got)
	}
}

// TestClassifySeen pins how one source's answer reads (row 4's "seen").
func TestClassifySeen(t *testing.T) {
	cases := []struct {
		name   string
		answer spv.TxSourceAnswer
		want   seenClass
	}{
		{"fault", spv.TxSourceAnswer{Source: spv.BEEFSourceARC, Err: errors.New("x")}, seenUnclear},
		{"arc not found", arcNotFound(), seenNo},
		{"woc not found", wocNotFound(), seenNo},
		{"woc mempool", wocSaw(), seenYes},
		{"woc block", spv.TxSourceAnswer{Source: spv.BEEFSourceWoC, Found: true, BlockEvidence: true}, seenMinedUnproven},
		{"arc seen", arcSaid("SEEN_ON_NETWORK"), seenYes},
		{"arc seen multiple", arcSaid("SEEN_MULTIPLE_NODES"), seenYes},
		{"arc accepted", arcSaid("ACCEPTED_BY_NETWORK"), seenYes},
		{"arc rejected is not seen", arcSaid("REJECTED"), seenNo},
		{"arc unknown is not seen", arcSaid("UNKNOWN"), seenNo},
		{"arc double spend is not seen", arcSaid("DOUBLE_SPEND_ATTEMPTED"), seenNo},
		{"arc orphan is not seen", arcSaid("SEEN_IN_ORPHAN_MEMPOOL"), seenNo},
		{"arc stale block is not seen", spv.TxSourceAnswer{Source: spv.BEEFSourceARC, Found: true, Status: "MINED_IN_STALE_BLOCK", BlockEvidence: true}, seenNo},
		{"arc stored is not seen", arcSaid("STORED"), seenNo},
		{"arc mined unproven", arcMinedAt(9), seenMinedUnproven},
		{"arc confirmed claim", arcSaid("CONFIRMED"), seenMinedUnproven},
		{"arc unrecognised", arcSaid("SOMETHING_NEW"), seenUnclear},
		{"unknown source", spv.TxSourceAnswer{Source: "other", Found: true, Status: "SEEN_ON_NETWORK"}, seenUnclear},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifySeen(tc.answer); got != tc.want {
				t.Fatalf("classifySeen = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestCombineSeen(t *testing.T) {
	cases := []struct {
		name    string
		answers []spv.TxSourceAnswer
		want    seenClass
	}{
		{"no answers", nil, seenUnclear},
		{"both not found", []spv.TxSourceAnswer{arcNotFound(), wocNotFound()}, seenNo},
		{"rejected and not found", []spv.TxSourceAnswer{arcSaid("REJECTED"), wocNotFound()}, seenNo},
		{"one sighting wins over a fault", []spv.TxSourceAnswer{sourceFault(spv.BEEFSourceARC, "down"), wocSaw()}, seenYes},
		{"a fault short of a sighting", []spv.TxSourceAnswer{arcNotFound(), sourceFault(spv.BEEFSourceWoC, "down")}, seenUnclear},
		{"mined claim beats a fault", []spv.TxSourceAnswer{arcMinedAt(3), sourceFault(spv.BEEFSourceWoC, "down")}, seenMinedUnproven},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := combineSeen(tc.answers); got != tc.want {
				t.Fatalf("combineSeen = %d, want %d", got, tc.want)
			}
		})
	}
	if namesBlock([]spv.TxSourceAnswer{arcSaid("SEEN_ON_NETWORK"), wocNotFound()}) {
		t.Fatal("no source named a block")
	}
	if !namesBlock([]spv.TxSourceAnswer{arcNotFound(), arcMinedAt(5)}) {
		t.Fatal("a mined answer names a block")
	}
}
