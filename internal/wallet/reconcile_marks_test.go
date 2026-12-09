package wallet

import (
	"fmt"
	"testing"
	"time"
)

// spendMarks is a probe answer for T with the spend check of each outpoint
// in faulted faulting and of each in answered answering.
func spendMarks(faulted, answered []string) evidenceMarks {
	var m evidenceMarks
	m.add(sourceProbe, "t", false)
	for _, outpoint := range faulted {
		m.add(sourceSpend, outpoint, true)
	}
	for _, outpoint := range answered {
		m.add(sourceSpend, outpoint, false)
	}
	return m
}

// runPasses notes each pass's cycles, three hours apart, and returns each
// pass's end.
func runPasses(p *reconcilePass, passes int, cycles ...[]unsettledRow) (settled []bool, stuck []int) {
	start := time.Now()
	for pass := 0; pass < passes; pass++ {
		for i, rows := range cycles {
			p.note(cycleOutcome{started: i == 0, unsettled: rows})
		}
		ok, _, n := p.end(start.Add(time.Duration(3*pass)*time.Hour), false)
		settled, stuck = append(settled, ok), append(stuck, n)
	}
	return settled, stuck
}

// TestReconcilePassStuckNeedsEverySubjectAnswered: a row's lookup marks fold
// over a pass per subject. Row 9 is examined twice in each pass: once the
// spend check of a faults and b's answers, once the other way round, so
// every subject that faulted also answered in that pass and three full
// passes over six hours count it stuck. Row 10 gets the same answers but a
// faults both times: never stuck, so the wallet stays unsettled. Alone,
// row 9 settles the wallet.
func TestReconcilePassStuckNeedsEverySubjectAnswered(t *testing.T) {
	ab, ba := spendMarks([]string{"a"}, []string{"b"}), spendMarks([]string{"b"}, []string{"a"})
	var p reconcilePass
	settled, stuck := runPasses(&p, 3,
		[]unsettledRow{{id: 9, upstream: true, marks: ab}, {id: 10, upstream: true, marks: ab}},
		[]unsettledRow{{id: 9, upstream: true, marks: ba}, {id: 10, upstream: true, marks: ab}})
	if fmt.Sprint(settled, stuck) != "[false false false] [0 0 1]" {
		t.Fatalf("settled %v, stuck %v: only the row whose every faulted subject answered turns stuck", settled, stuck)
	}
	var alone reconcilePass
	if settled, stuck := runPasses(&alone, 3, []unsettledRow{{id: 9, upstream: true, marks: ab}},
		[]unsettledRow{{id: 9, upstream: true, marks: ba}}); !settled[2] || stuck[2] != 1 {
		t.Fatalf("settled %v, stuck %v: a row whose every faulted subject answered can settle the wallet", settled, stuck)
	}
}

// TestReconcilePassMarksOverflowNeverStuck: a row with more lookup subjects
// than its marks keep never turns stuck, though every subject faulted and
// answered: the one left out could be a fault that never answered. A row
// with exactly the limit can.
func TestReconcilePassMarksOverflowNeverStuck(t *testing.T) {
	marks := func(n int) evidenceMarks {
		var m evidenceMarks
		for i := 0; i < n; i++ {
			m.add(sourceSpend, fmt.Sprintf("outpoint-%d", i), true)
			m.add(sourceSpend, fmt.Sprintf("outpoint-%d", i), false)
		}
		return m
	}
	over, full := marks(reconcileMarkLimit+1), marks(reconcileMarkLimit)
	if !over.overflow || len(over.marks) != reconcileMarkLimit || full.overflow {
		t.Fatalf("over: overflow %v with %d marks; full: overflow %v", over.overflow, len(over.marks), full.overflow)
	}
	var p reconcilePass
	if settled, stuck := runPasses(&p, 4, []unsettledRow{{id: 11, upstream: true, marks: over}}); settled[3] || stuck[3] != 0 {
		t.Fatalf("settled %v, stuck %v: a row past the marks limit turned stuck", settled, stuck)
	}
	// An overflow in a later cycle of the pass holds when folded into an
	// earlier cycle's marks.
	var merged reconcilePass
	if settled, stuck := runPasses(&merged, 4, []unsettledRow{{id: 11, upstream: true, marks: full}},
		[]unsettledRow{{id: 11, upstream: true, marks: over}}); settled[3] || stuck[3] != 0 {
		t.Fatalf("settled %v, stuck %v: a merged overflow turned stuck", settled, stuck)
	}
	var limit reconcilePass
	if settled, stuck := runPasses(&limit, 3, []unsettledRow{{id: 12, upstream: true, marks: full}}); !settled[2] || stuck[2] != 1 {
		t.Fatalf("settled %v, stuck %v: a row at the marks limit can turn stuck", settled, stuck)
	}
}

// TestReconcilePassLocalCauseNeverMasksUnansweredFault: a row examined twice
// in a pass (the reorg pass's paging can read one row twice), once with an
// upstream fault on the proof of conflict x that never answered and once
// unsettled for a local cause (a shallow conflict, a write error), folds to
// a local cause. Its marks still carry x's fault, so it never turns stuck, in
// either order. Once x's proof answered too, the row can turn stuck.
func TestReconcilePassLocalCauseNeverMasksUnansweredFault(t *testing.T) {
	var faulted, recovered evidenceMarks
	faulted.add(sourceProbe, "t", false)
	faulted.add(sourceProof, "x", true)
	recovered = faulted.clone()
	recovered.add(sourceProof, "x", false)
	upstream := []unsettledRow{{id: 13, upstream: true, marks: faulted}}
	local := []unsettledRow{{id: 13}}
	for name, cycles := range map[string][][]unsettledRow{
		"upstream then local": {upstream, local},
		"local then upstream": {local, upstream},
	} {
		var p reconcilePass
		if settled, stuck := runPasses(&p, 4, cycles...); settled[3] || stuck[3] != 0 {
			t.Fatalf("%s: settled %v, stuck %v: a local cause masked an unanswered fault", name, settled, stuck)
		}
	}
	var p reconcilePass
	if settled, stuck := runPasses(&p, 3, []unsettledRow{{id: 13, upstream: true, marks: recovered}}, local); !settled[2] || stuck[2] != 1 {
		t.Fatalf("settled %v, stuck %v: a row whose faults all answered, also unsettled locally, can turn stuck", settled, stuck)
	}
	var plain reconcilePass
	if settled, stuck := runPasses(&plain, 3, local); !settled[2] || stuck[2] != 1 {
		t.Fatalf("settled %v, stuck %v: a row unsettled only for a local cause can turn stuck", settled, stuck)
	}
}
