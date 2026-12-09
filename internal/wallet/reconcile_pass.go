package wallet

import (
	"log/slog"
	"time"
)

// A pass settles the wallet when this process ran it from its first row,
// it failed no transaction, and every row it examined settled (see
// ReconcileSnapshot). A row left unsettled on reconcileStuckPasses full
// passes in a row, spanning at least reconcileStuckAge, is stuck: counted in
// the snapshot and no longer holding the wallet unsettled.
//
// Three passes and six hours, because passes alone come fast on a small
// wallet: a faulted lookup is held by the per-key backoff for up to two
// hours, and a held lookup reads as a fault, so three passes can fall
// within minutes of one provider hiccup. Six hours outlasts a full backoff
// cycle and a routine provider outage. A row whose fault was upstream is
// stuck only when, in that pass, every lookup subject that faulted for it
// (the probe of T, the spend check of one input's outpoint, the proof of
// one conflicting transaction) also gave that same row a usable answer
// about that same subject: an answer for another row, or about another
// input or another conflict of this row, is no evidence for it, so neither
// an outage nor a source down for one row or one outpoint marks it stuck;
// nor does a row with more subjects than its marks keep
// (reconcile_marks.go). A row the whole cycle budget
// cannot examine though it is not wide (a budget below the minimum) is
// never stuck. More than reconcileStuckMax stuck rows exclude none: that
// many is a fault, not a few bad rows.
const (
	reconcileStuckPasses  = 3
	reconcileStuckAge     = 6 * time.Hour
	reconcileStuckMax     = 16
	reconcilePassRowLimit = 4096 // unsettled rows a pass tracks; past it the pass cannot settle
	reconcileInfoEvery    = time.Hour
)

// unsettledRow is one examined row a pass cannot count as settled, by its
// wallet row id; upstream marks an upstream lookup fault as its cause, with
// the lookup subjects that answered the row or faulted for it; waiting
// marks a row that waits on the node rather than on its own answers: the
// whole cycle budget cannot examine it, or its conflict's block no longer
// held at the write (conflict_moved).
type unsettledRow struct {
	id       uint
	upstream bool
	waiting  bool
	marks    evidenceMarks
}

// passRow is one row's unsettled causes, folded over a pass.
type passRow struct {
	upstream bool
	waiting  bool
	marks    evidenceMarks
}

// stuckable reports whether the row may count as stuck once its streak is
// long enough: never a waiting row (short of budget, or its conflict's
// block moved, which local headers lagging also causes); a row with an upstream fault
// only when each lookup subject that faulted for it also gave it a usable
// answer, with no subject left out of its marks. That holds too when another
// examination in the pass left the row unsettled for a local cause (a row
// read twice by the reorg pass): its marks still carry the earlier faults.
func (r passRow) stuckable() bool {
	if r.waiting || r.marks.unanswered() {
		return false
	}
	return !r.upstream || r.marks.recovered()
}

type reconcileStreak struct {
	passes int
	since  time.Time
}

// reconcilePass is the running pass as the loop sees it, and the rows left
// unsettled on consecutive full passes. It is held under Reconciler.mu.
type reconcilePass struct {
	sinceBoot bool // the running pass began in this process
	overflow  bool // more unsettled rows than the pass tracks
	rows      map[uint]passRow
	history   map[uint]reconcileStreak
}

// note folds one cycle into the running pass.
func (p *reconcilePass) note(outcome cycleOutcome) {
	if outcome.started {
		p.sinceBoot, p.overflow, p.rows = true, false, make(map[uint]passRow)
	}
	for _, row := range outcome.unsettled {
		if seen, ok := p.rows[row.id]; ok {
			seen.marks.merge(row.marks)
			p.rows[row.id] = passRow{
				upstream: seen.upstream && row.upstream, waiting: seen.waiting || row.waiting, marks: seen.marks,
			}
			continue
		}
		if len(p.rows) >= reconcilePassRowLimit {
			p.overflow = true
			continue
		}
		if p.rows == nil {
			p.rows = make(map[uint]passRow)
		}
		p.rows[row.id] = passRow{upstream: row.upstream, waiting: row.waiting, marks: row.marks.clone()}
	}
}

// canSettle reports whether the running pass may still settle the wallet.
func (p *reconcilePass) canSettle(dirty bool) bool {
	return p.sinceBoot && !p.overflow && !dirty
}

// end closes the running pass: whether it settled the wallet, how many rows
// it left unsettled, and how many of those are stuck. A pass that was not
// full (resumed from an earlier process's cursor, or past the row limit)
// settles nothing and breaks every row's streak.
func (p *reconcilePass) end(now time.Time, dirty bool) (settled bool, unsettled, stuck int) {
	full := p.sinceBoot && !p.overflow
	unsettled = len(p.rows)
	if p.overflow {
		unsettled = reconcilePassRowLimit + 1
	}
	history := make(map[uint]reconcileStreak)
	if full {
		for id, row := range p.rows {
			streak := p.history[id]
			if streak.passes == 0 {
				streak.since = now
			}
			streak.passes++
			history[id] = streak
			if streak.passes >= reconcileStuckPasses && now.Sub(streak.since) >= reconcileStuckAge && row.stuckable() {
				stuck++
			}
		}
	}
	p.history = history
	blocking := unsettled - stuck
	if stuck > reconcileStuckMax {
		blocking = unsettled
	}
	settled = full && !dirty && blocking == 0
	p.sinceBoot, p.overflow, p.rows = false, false, nil
	return settled, unsettled, stuck
}

// lookupShort records a row that is not wide but needs more lookups than a
// whole cycle's budget (a budget below the minimum): counted, unsettled, and
// never stuck, so it keeps the wallet unsettled until the budget is raised.
func (c *reconcileCycle) lookupShort(it *reconcileItem) {
	c.counts.LookupShort++
	c.wait(it)
}

// conflictMoved records a row whose conflict's block, or the root conflict
// of the dead parent it rests on, no longer held right before a write or at
// its decision (reconcile_pin.go): counted, unsettled, and never stuck, since
// the chain moving or local headers lagging says nothing about the row; a
// later cycle decides again on fresh evidence.
func (c *reconcileCycle) conflictMoved(it *reconcileItem) {
	c.counts.ConflictMoved++
	c.wait(it)
}

// wait leaves a row unsettled for a cause that is the node's, not the row's,
// so it never counts toward stuck.
func (c *reconcileCycle) wait(it *reconcileItem) {
	c.unsettled = append(c.unsettled, unsettledRow{id: it.row.ID, waiting: true})
}

// reconcileLogged is what the last info-level cycle line said.
type reconcileLogged struct {
	at     time.Time
	failed bool
	pass   [3]int // settled, unsettled, stuck of the last pass logged
}

// cycleLevel is the level of a cycle's line: info when the cycle changed
// the wallet (mined, failed, re-posted), when cycles start or stop failing,
// or when a pass ends with another outcome than the last one logged; a
// failed cycle, a pass end or a cycle with errors that changed none of that
// is logged at info at most once an hour; anything else at debug. It is
// called from the loop's goroutine only.
func (r *Reconciler) cycleLevel(outcome cycleOutcome, snap ReconcileSnapshot, err error) slog.Level {
	counts := snap.Cycle
	now := r.now()
	pass := r.logged.pass
	if outcome.ended && err == nil {
		settled := 0
		if snap.Settled {
			settled = 1
		}
		pass = [3]int{settled, snap.LastPassUnsettled, snap.Stuck}
	}
	info := counts.Mined+counts.FailedConflict+counts.FailedAncestry+counts.Swept+
		counts.Relinquished+counts.BackfillProven+counts.ReorgBlocks > 0 ||
		(err != nil) != r.logged.failed || pass != r.logged.pass
	notable := err != nil || outcome.ended || counts.Errors+counts.BackfillErrors+counts.TooWide+counts.LookupShort+counts.ConflictMoved+counts.RelinquishWaiting+counts.ReorgRefused+counts.HoldsDropped > 0
	if !info && !(notable && now.Sub(r.logged.at) >= reconcileInfoEvery) {
		return slog.LevelDebug
	}
	r.logged = reconcileLogged{at: now, failed: err != nil, pass: pass}
	return slog.LevelInfo
}
