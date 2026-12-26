package wallet

import "time"

// publish folds one cycle's outcome into the snapshot. A failed cycle's
// outcome is dropped: its rows are examined again. A dead record it wrote
// still clears every pass's settled state, and any reorg step it ran clears
// the reorg handling's (dropReorg).
func (r *Reconciler) publish(outcome cycleOutcome, err error) ReconcileSnapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := &r.snap
	s.Cycles++
	s.LastCycleAt = r.now()
	counts := outcome.counts
	if err != nil {
		r.faults++
		s.LastCycleFailed = true
		if outcome.recorded {
			r.mainSettled, r.fillSettled, r.reorgSettled = false, false, false
			s.Settled = false
		}
		r.dropReorg()
		counts.Backlog = s.Backlog
		s.Cycle = counts
		s.Totals.add(counts)
		r.noteRepairPasses()
		return *s
	}
	// The pending pass is folded in even when the backfill then failed: its
	// part of the cycle completed. The cycle still counts as failed.
	if outcome.fillErr != nil {
		r.faults++
		s.LastCycleFailed = true
	} else {
		r.faults = 0
		s.LastCycleFailed = false
	}
	r.pass.note(outcome)
	if outcome.ended {
		r.mainSettled, s.LastPassUnsettled, s.Stuck = r.pass.end(r.now(), outcome.endedDirty)
		s.PassesCompleted++
	}
	if outcome.dirty {
		r.mainSettled = false
	}
	if fill := outcome.fill; fill != nil {
		r.fill.note(*fill)
		if fill.ended {
			r.fillSettled, s.BackfillUnsettled, s.BackfillStuck = r.fill.end(r.now(), fill.endedDirty)
			s.BackfillPasses++
		}
		if fill.dirty {
			r.fillSettled = false
		}
	}
	r.publishReorg(outcome)
	if outcome.recorded {
		r.mainSettled, r.fillSettled, r.reorgSettled = false, false, false
	}
	if outcome.strandedOK {
		s.Stranded = outcome.stranded
	}
	s.Settled = r.mainSettled && r.fillSettled && (r.reorgStore == nil || r.reorgSettled && r.reorgCaught)
	if s.Settled {
		s.RecheckingAfterRestart = false
	}
	// The backlog is both passes' rows still to examine. A cycle whose
	// backfill did not run keeps the backfill's last estimate.
	main := passBacklog(r.mainSettled, &outcome, &r.pass)
	if fill := outcome.fill; fill != nil {
		r.fillBacklog = passBacklog(r.fillSettled, fill, &r.fill)
		r.fillTerminal, r.fillOutstanding = fill.terminalLast, passOutstanding(r.fillSettled, fill, &r.fill)
	} else if r.fillSettled {
		r.fillBacklog, r.fillOutstanding = 0, 0
	}
	s.BackfillBacklog = r.fillBacklog
	s.Backlog = main + r.fillBacklog
	s.BackfillTerminal, s.BackfillOutstanding = r.fillTerminal, r.fillOutstanding
	s.Outstanding = main + r.fillOutstanding
	counts.Backlog = s.Backlog
	s.Cycle = counts
	s.Totals.add(counts)
	if s.Settled && !r.persistSettledLocked(*s) {
		r.mainSettled, r.fillSettled = false, false
		r.reorgSettled, r.reorgCaught = false, false
		s.Settled = false
	}
	r.noteRepairPasses()
	return *s
}

// noteRepairPasses sets RepairPasses: the passes completed since the repair
// last became active. While the repair is not active the count's base moves
// up to PassesCompleted and RepairPasses is 0, so the next activation (a new
// wallet transaction clears Settled, or a cycle fails) starts from 0. It runs
// at the end of publish, with r.mu held.
func (r *Reconciler) noteRepairPasses() {
	s := &r.snap
	if !s.RepairActive() {
		r.repairBase, s.RepairPasses = s.PassesCompleted, 0
		return
	}
	s.RepairPasses = s.PassesCompleted - r.repairBase
}

// publishReorg folds the reorg step's outcome in (reconcile_reorg.go). The
// reorg pass settles by the pending pass's rules; the catch-up's check is
// caught up only in a cycle that reached the tip clean, which a refused
// catch-up step never does.
func (r *Reconciler) publishReorg(outcome cycleOutcome) {
	if r.reorgStore == nil {
		return
	}
	s := &r.snap
	r.reorgCaught = outcome.reorgCaught
	if reorg := outcome.reorg; reorg != nil {
		r.reorgPass.note(*reorg)
		if reorg.ended {
			r.reorgSettled, s.ReorgUnsettled, s.ReorgStuck = r.reorgPass.end(r.now(), reorg.endedDirty)
			r.reorgNext = r.now().Add(r.cfg.Interval)
		}
		if reorg.dirty || reorg.started && !reorg.ended {
			r.reorgSettled = false
		}
	}
}

// dropReorg handles a failed cycle that ran any reorg step: it handed a
// reorg to the toolbox, refused one, or ran the reorg pass, whose outcome is
// dropped. The reorg handling is neither settled nor caught up, the running
// reorg pass cannot settle (rows it examined were dropped), and the next
// pass is due at once. A handed-over reorg is also marked durably on the
// reorg pass's cursor (invalidate), for a restart.
func (r *Reconciler) dropReorg() {
	if !r.reorgWork {
		return
	}
	r.reorgSettled, r.reorgCaught, r.snap.Settled = false, false, false
	r.reorgPass.sinceBoot = false
	r.reorgNext = time.Time{}
}

// passBacklog estimates one pass's rows to examine before it can settle: none
// once settled; the whole scope when its pass just ended unsettled; the rest
// of a pass that can still settle; else the rest plus another full pass.
func passBacklog(settled bool, outcome *cycleOutcome, pass *reconcilePass) int64 {
	switch {
	case settled:
		return 0
	case outcome.ended:
		return outcome.total
	case pass.canSettle(outcome.dirty):
		return outcome.remaining
	}
	return outcome.remaining + outcome.total
}

// RowsLeft reports whether rows are still left to examine or unsettled in a
// way that keeps the wallet unsettled: a backlog, or a pass's unsettled rows
// less its stuck ones, by the pass's own rule (reconcilePass.end): stuck
// rows hold nothing back unless there are more than reconcileStuckMax of
// them. The counters are the last pass's, so a settled wallet with stuck
// rows reads as none left.
func (s ReconcileSnapshot) RowsLeft() bool {
	blocking := func(unsettled, stuck int) bool {
		if stuck > reconcileStuckMax {
			return unsettled > 0
		}
		return unsettled-stuck > 0
	}
	return s.Backlog > 0 || blocking(s.LastPassUnsettled, s.Stuck) ||
		blocking(s.BackfillUnsettled, s.BackfillStuck) || blocking(s.ReorgUnsettled, s.ReorgStuck)
}
