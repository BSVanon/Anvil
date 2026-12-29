package main

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
)

// gaspRunStats counts what one sync run did with its (peer, topic) pairs: how
// many pulls ran to the end without an error, how many failed, and how many
// pairs sat out their backoff window. A pair in backoff is the backoff doing
// its job, but a run in which no pair completed and at least one failed or sat
// out its window has synced nothing, so it must not look like a fresh sync. A
// run with no due pairs at all (nothing configured, no topics, or no peers
// found) has nothing to be behind on and keeps counting as a fresh sync.
type gaspRunStats struct {
	completed       int
	failed          int
	backingOff      int
	precheckRefused int
	quotaSkipped    int
}

func (s *gaspRunStats) notePrecheckRefusal() { s.precheckRefused++ }

func (s *gaspRunStats) noteQuotaSkip() { s.quotaSkipped++ }

// note counts one pair's result from runBackedOffGASPPull.
func (s *gaspRunStats) note(skipped bool, err error) {
	switch {
	case skipped:
		s.backingOff++
	case err == nil:
		s.completed++
	default:
		s.failed++
	}
}

// stalled reports a run that had pairs but pulled none of them.
func (s *gaspRunStats) stalled() bool {
	return s.completed == 0 && s.failed+s.backingOff > 0
}

func runGASPOnce(ctx context.Context, logger *slog.Logger, tracker *gaspstatus.Tracker, operation string, runTimeoutSecs int, initial bool, syncRun func(context.Context, *gaspRunStats) error) {
	runCtx, cancel := context.WithTimeout(ctx, time.Duration(runTimeoutSecs)*time.Second)
	defer cancel()
	runCtx, cancelBytes := context.WithCancelCause(runCtx)
	defer cancelBytes(nil)
	runCtx = withGASPRunBytes(runCtx, &gaspRunBytes{limit: gaspRunByteLimitFrom(ctx), cancel: cancelBytes})
	var stats gaspRunStats
	runCtx = withGASPRunStats(runCtx, &stats)
	err := netguard.Contain(logger, operation, func() error { return syncRun(runCtx, &stats) })
	// The timer can fire after a clean sync and before we record the result.
	if runCtx.Err() == nil || (err == nil && stats.failed == 0 && stats.backingOff == 0) {
		recordGASPRun(logger, tracker, &stats, err, initial)
		return
	}
	tracker.SetBackingOffPairs(stats.backingOff)
	if ctx.Err() == nil && errors.Is(context.Cause(runCtx), errGASPRunBytesReached) {
		logger.Warn("GASP sync run reached its byte limit. The next run continues",
			"limit_bytes", gaspRunByteLimitFrom(ctx), "completed", stats.completed, "failed", stats.failed,
			"backing_off", stats.backingOff, "root_precheck_refused", stats.precheckRefused, "quota_skipped", stats.quotaSkipped)
		return
	}
	if ctx.Err() == nil && runCtx.Err() == context.DeadlineExceeded {
		logger.Warn("GASP sync run reached its time limit. The next run continues",
			"limit_secs", runTimeoutSecs, "completed", stats.completed, "failed", stats.failed,
			"backing_off", stats.backingOff, "root_precheck_refused", stats.precheckRefused, "quota_skipped", stats.quotaSkipped)
	}
}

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
		// Preserve the quiet level the process handler used to derive from the error.
		level := slog.LevelError
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			level = slog.LevelDebug
		}
		logger.Log(context.Background(), level, message, "error_class", netguard.ErrorClass(err), "root_precheck_refused", stats.precheckRefused)
	case stats.stalled():
		logger.Warn("GASP sync pulled nothing: every pair that was due failed or is backing off", "failed", stats.failed, "backing_off", stats.backingOff, "root_precheck_refused", stats.precheckRefused)
	case stats.quotaSkipped > 0:
		logger.Info("GASP sync run left quota-full topics unsynced", "topics", stats.quotaSkipped, "root_precheck_refused", stats.precheckRefused)
	default:
		if tracker != nil {
			tracker.RecordSuccess()
		}
		logger.Info("GASP sync run completed", "root_precheck_refused", stats.precheckRefused)
	}
}

type gaspRunStatsKey struct{}

func withGASPRunStats(ctx context.Context, stats *gaspRunStats) context.Context {
	return context.WithValue(ctx, gaspRunStatsKey{}, stats)
}

func gaspRunStatsFrom(ctx context.Context) *gaspRunStats {
	stats, _ := ctx.Value(gaspRunStatsKey{}).(*gaspRunStats)
	return stats
}

// registerSyncBackoffHealthCheck exposes the count of pairs backing off to the
// operator. It is a count only, never a peer or topic, and the check is
// operator-only, so public status names nothing.
func registerSyncBackoffHealthCheck(srv *api.Server, tracker *gaspstatus.Tracker) {
	if tracker == nil {
		return
	}
	srv.RegisterOperatorHealthCheck("overlay_sync_backoff", tracker.BackoffWarning)
}
