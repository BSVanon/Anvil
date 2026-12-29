package wallet

import (
	"context"
	"strconv"

	"github.com/BSVanon/Anvil/internal/netguard"
)

// The terminal tally (reconcile_terminal.go) is display only: it never
// decides a row. A backfill pass counts the rows it skipped as terminal or
// marked terminal. The count of the last pass that ran whole in this process
// is kept under reconcileTerminalCount, so a restart can tell the real
// backlog before its first pass ends. It is an estimate: marks found no
// longer holding, or new ones, move it by the next pass.

// tallyTerminal folds this cycle's terminal rows into the backfill's
// running pass and sets fill's terminal estimates. It runs on the cycle's
// goroutine, once the backfill's cursor is written.
func (c *reconcileCycle) tallyTerminal(ctx context.Context, fill *cycleOutcome) {
	r := c.r
	if !r.termRead {
		if count, err := readTerminalCount(ctx, r.store); err == nil {
			r.termLast, r.termSaved, r.termRead = count, count, true
		}
	}
	if fill.started {
		r.termRun, r.termFull = 0, true
	}
	r.termRun += int64(c.counts.BackfillTerminalSkipped + c.counts.BackfillTerminalMarked)
	if !fill.ended {
		fill.terminalLast, fill.terminalAhead = r.termLast, max(r.termLast-r.termRun, 0)
		return
	}
	if r.termFull {
		// Compared with the count last stored, never with an estimate: a
		// failed write stays due, and a resumed pass's figure is display only.
		if r.termRun != r.termSaved || !r.termRead {
			value := []byte(strconv.FormatInt(r.termRun, 10))
			if err := r.store.SetKeyValue(ctx, reconcileTerminalCount, value); err != nil {
				r.logger.DebugContext(ctx, "wallet reconcile terminal count not written", "error_class", netguard.ErrorClass(err))
			} else {
				r.termSaved, r.termRead = r.termRun, true
			}
		}
		r.termLast = r.termRun
	} else {
		r.termLast = max(r.termLast, r.termRun) // a resumed pass saw only part of the scope: display only
	}
	r.termRun, r.termFull = 0, false
	fill.terminalLast, fill.terminalAhead = r.termLast, 0
}

// passOutstanding is passBacklog without the terminal rows: the backfill's
// rows still to examine, not skip, before it can settle.
func passOutstanding(settled bool, outcome *cycleOutcome, pass *reconcilePass) int64 {
	ahead := max(outcome.remaining-outcome.terminalAhead, 0)
	whole := max(outcome.total-outcome.terminalLast, 0)
	switch {
	case settled:
		return 0
	case outcome.ended:
		return whole
	case pass.canSettle(outcome.dirty):
		return ahead
	}
	return ahead + whole
}

// seedTerminal sets the restart estimate (markRestartRecheck): the failed
// rows to examine are the failed count less the last full pass's terminal
// rows. It is called with r.mu held.
func (r *Reconciler) seedTerminal(pending, failed, terminal int64) {
	r.fillTerminal = min(terminal, failed)
	r.fillOutstanding = failed - r.fillTerminal
	r.snap.BackfillTerminal = r.fillTerminal
	r.snap.BackfillOutstanding = r.fillOutstanding
	r.snap.Outstanding = pending + r.fillOutstanding
}
