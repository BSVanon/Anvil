package main

import (
	"log/slog"

	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
)

// gaspRunStats counts what one sync run did with its (peer, topic) pairs: how
// many pulls ran to the end without an error, and how many pairs sat out their
// backoff window. A pair in backoff is the backoff doing its job and fails
// nothing, but a run in which every pair that was due is backing off has synced
// nothing, so it must not look like a fresh sync.
type gaspRunStats struct {
	completed  int
	backingOff int
}

// note counts one pair's result from runBackedOffGASPPull.
func (s *gaspRunStats) note(skipped bool, err error) {
	switch {
	case skipped:
		s.backingOff++
	case err == nil:
		s.completed++
	}
}

// stalled reports a run that had pairs but pulled none of them.
func (s *gaspRunStats) stalled() bool { return s.backingOff > 0 && s.completed == 0 }

// recordGASPRun finishes one run: the gauge of pairs in backoff is updated, an
// error is logged, and the tracker's last-sync time moves only for a run that
// neither failed nor stalled behind backoff.
func recordGASPRun(logger *slog.Logger, tracker *gaspstatus.Tracker, stats *gaspRunStats, err error, initial bool) {
	tracker.SetBackingOffPairs(stats.backingOff)
	switch {
	case err != nil:
		message := "StartGASPSync failed"
		if initial {
			message = "initial StartGASPSync failed"
		}
		logger.Error(message, "error", err)
	case stats.stalled():
		logger.Warn("GASP sync pulled nothing: every pair that was due is backing off", "pairs", stats.backingOff)
	default:
		if tracker != nil {
			tracker.RecordSuccess()
		}
	}
}
