package wallet

import "slices"

// reconcileMarkLimit is the most lookup subjects a row's marks keep. A row
// with more never turns stuck on an upstream fault: the mark left out could
// be a fault that never got an answer.
const reconcileMarkLimit = 64

// evidenceMark is one lookup subject of a row and what it gave the row: a
// usable answer, a fault, or both (over the cycles of a pass). The subject
// is the txid probed (sourceProbe, the probe's proof fetch included), the
// outpoint checked (sourceSpend), or the conflicting txid whose proof was
// read (sourceProof).
type evidenceMark struct {
	source   evidenceSource
	subject  string
	answered bool
	faulted  bool
}

// evidenceMarks is a row's lookup subjects, at most reconcileMarkLimit of
// them. overflow says a mark found no room.
type evidenceMarks struct {
	marks    []evidenceMark
	overflow bool
}

// add records that the lookup of subject by source faulted for the row, or
// gave it a usable answer.
func (m *evidenceMarks) add(source evidenceSource, subject string, fault bool) {
	m.put(evidenceMark{source: source, subject: subject, answered: !fault, faulted: fault})
}

func (m *evidenceMarks) put(mark evidenceMark) {
	for i := range m.marks {
		if have := &m.marks[i]; have.source == mark.source && have.subject == mark.subject {
			have.answered = have.answered || mark.answered
			have.faulted = have.faulted || mark.faulted
			return
		}
	}
	if len(m.marks) >= reconcileMarkLimit {
		m.overflow = true
		return
	}
	m.marks = append(m.marks, mark)
}

// merge folds other's marks into m.
func (m *evidenceMarks) merge(other evidenceMarks) {
	m.overflow = m.overflow || other.overflow
	for _, mark := range other.marks {
		m.put(mark)
	}
}

// clone is a copy of m that shares no memory with it.
func (m evidenceMarks) clone() evidenceMarks {
	return evidenceMarks{marks: slices.Clone(m.marks), overflow: m.overflow}
}

// unanswered reports whether some subject faulted for the row and never gave
// it a usable answer, or a mark found no room (it could be such a fault).
func (m evidenceMarks) unanswered() bool {
	if m.overflow {
		return true
	}
	for _, mark := range m.marks {
		if mark.faulted && !mark.answered {
			return true
		}
	}
	return false
}

// recovered reports whether some subject faulted for the row and every
// subject that faulted also gave it a usable answer, with no mark left out.
// An answer about one subject (another input's outpoint, another conflict's
// proof) is no evidence about another.
func (m evidenceMarks) recovered() bool {
	if m.unanswered() {
		return false
	}
	for _, mark := range m.marks {
		if mark.faulted {
			return true
		}
	}
	return false
}
