package api

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BSVanon/Anvil/internal/config/settings"
	"github.com/BSVanon/Anvil/internal/doctor"
)

// restartHourKey is the settings key that lets the node restart itself, once
// a day at a UTC hour, to apply saved settings that wait for a restart.
const restartHourKey = "node.settings_restart_hour"

// restartHourRefusal is the fixed answer to an out-of-range hour. It repeats
// config.ErrSettingsRestartHour.Error(); a test keeps the two equal.
const restartHourRefusal = "node.settings_restart_hour must be a whole number from 0 to 23 (UTC hour)"

const (
	// selfRestartQuiet is the least time between any two restarts of the
	// daemon: a node that started less than this long ago never restarts
	// itself, so a node rebooted earlier in the hour skips.
	selfRestartQuiet = time.Hour
	// selfRestartHealthRetry spaces doctor runs while the node is unhealthy.
	selfRestartHealthRetry = 5 * time.Minute
	hourUnset              = int32(-1)
)

// selfRestartState holds the live hour and the scheduler's memory. The hour is
// swapped by the settings overlay poll and by PATCH /admin/settings.
type selfRestartState struct {
	hour atomic.Int32 // hourUnset when off

	mu             sync.Mutex
	lastRestart    time.Time // last self-restart this process requested
	healthFailedAt time.Time // when the doctor last showed a failing row
	startedAt      time.Time
	markerWarned   bool
}

func (st *selfRestartState) init(cfg AdminConfig) {
	st.hour.Store(hourUnset)
	if h := cfg.SettingsRestartHour; h != nil && *h >= 0 && *h <= 23 {
		st.hour.Store(int32(*h))
	}
	st.startedAt = cfg.StartedAt
	if st.startedAt.IsZero() {
		st.startedAt = time.Now()
	}
}

func (st *selfRestartState) setHour(hour *int) {
	if hour == nil {
		st.hour.Store(hourUnset)
		return
	}
	st.hour.Store(int32(*hour))
}

func (st *selfRestartState) liveHour() (int, bool) {
	h := st.hour.Load()
	return int(h), h != hourUnset
}

// restartHourValue reads a settings entry value: nil is unset, an integer
// 0-23 is the hour. Anything else is invalid and leaves the live hour alone.
func restartHourValue(value any) (*int, bool) {
	var hour int
	switch v := value.(type) {
	case nil:
		return nil, true
	case int:
		hour = v
	case int64:
		hour = int(v)
	default:
		return nil, false
	}
	if hour < 0 || hour > 23 {
		return nil, false
	}
	return &hour, true
}

// applyRestartHourAnswers swaps the live hour at once when a PATCH changed it.
// It reports false when the saved value cannot be read back.
func (s *Server) applyRestartHourAnswers(store *settings.Store, answers []settings.Answer) bool {
	for _, answer := range answers {
		if answer.Key != restartHourKey {
			continue
		}
		entry, err := store.Get(restartHourKey)
		if err != nil {
			return false
		}
		hour, ok := restartHourValue(entry.Value)
		if !ok {
			return false
		}
		s.admin.selfRestart.setHour(hour)
		return true
	}
	return true
}

func (a *adminState) now() time.Time {
	if a.cfg.Now != nil {
		return a.cfg.Now()
	}
	return time.Now()
}

// restartScheduledAt is when the next self-restart is due, for a caller that
// already knows saved settings are waiting. While the hour is under way it is
// the start of that hour; once the day's restart is done, or the hour is over,
// it is the same hour tomorrow. It reports false when the hour is unset.
func (a *adminState) restartScheduledAt(now time.Time) (time.Time, bool) {
	hour, set := a.selfRestart.liveHour()
	if !set {
		return time.Time{}, false
	}
	now = now.UTC()
	start := time.Date(now.Year(), now.Month(), now.Day(), hour, 0, 0, 0, time.UTC)
	last := a.lastSelfRestart()
	if sameUTCDay(last, now) || !now.Before(start.Add(time.Hour)) {
		return start.AddDate(0, 0, 1), true
	}
	return start, true
}

func sameUTCDay(a, b time.Time) bool {
	if a.IsZero() || b.IsZero() {
		return false
	}
	ay, am, ad := a.UTC().Date()
	by, bm, bd := b.UTC().Date()
	return ay == by && am == bm && ad == bd
}

// waitingRestartKeys reports whether saved settings wait for a restart.
func (a *adminState) waitingRestartKeys() bool {
	if a.cfg.RestartNeededKeys == nil {
		return false
	}
	return len(a.cfg.RestartNeededKeys()) > 0
}

func (s *Server) adminDoctorSelfRestartResults() []doctor.Result {
	a := s.admin
	if !a.waitingRestartKeys() {
		return nil
	}
	due, ok := a.restartScheduledAt(a.now())
	if !ok {
		return nil
	}
	return []doctor.Result{{
		ID: doctor.RestartScheduledID, Status: doctor.StatusOK,
		Summary: "the node will restart itself to apply saved settings",
		Fields:  map[string]any{"due_at": due.UTC().Format(time.RFC3339)},
	}}
}

// SelfRestartTick runs the self-restart rule once. The daemon calls it every
// minute; tests call it with a fake clock. It restarts the daemon process only,
// through the path POST /admin/restart uses, and reports whether it did.
func (s *Server) SelfRestartTick(ctx context.Context) bool {
	a := s.admin
	hour, set := a.selfRestart.liveHour()
	if !set {
		return false
	}
	now := a.now().UTC()
	if now.Hour() != hour || a.restartPending.Load() {
		return false
	}
	if !a.waitingRestartKeys() {
		return false
	}
	st := &a.selfRestart
	last := a.lastSelfRestart()
	if sameUTCDay(last, now) || now.Sub(st.startedAt) < selfRestartQuiet || now.Sub(last) < selfRestartQuiet {
		return false
	}
	if a.cfg.UpgradeInProgress != nil && a.cfg.UpgradeInProgress() {
		return false
	}
	if !s.selfRestartHealthy(ctx, now) {
		return false
	}
	// The record is written before the restart, so a daemon that comes back
	// up knows today's restart is done even if this process never reports.
	if !a.recordSelfRestart(now) {
		s.logSelfRestartRefusal()
		return false
	}
	a.adminMu.Lock()
	first := a.restartPending.CompareAndSwap(false, true)
	a.adminMu.Unlock()
	if !first {
		return false
	}
	s.selfRestartLogger().Info("restarting the daemon to apply saved settings (node.settings_restart_hour)")
	s.launchRestart(first)
	return true
}

// selfRestartHealthy is true when the operator doctor report, the one GET
// /admin/doctor answers with, has no row with status fail. A failing row
// stands for something a restart is not known to fix, such as a full disk or a
// missing wallet, so the settings keep waiting and the operator sees the row.
// Warnings never block. A failed run is not repeated for five minutes.
//
// The root-observed rows (and the freshness row of their file) are not
// consulted: root's snapshot can be up to 15 minutes old, most of them are
// standing conditions of the box that a restart neither causes nor cures
// (one orphan process would hold every node's restart), and the daemon
// answering this check already shows the service is up.
func (s *Server) selfRestartHealthy(ctx context.Context, now time.Time) bool {
	st := &s.admin.selfRestart
	st.mu.Lock()
	failedAt := st.healthFailedAt
	st.mu.Unlock()
	if !failedAt.IsZero() && now.Sub(failedAt) < selfRestartHealthRetry {
		return false
	}
	report, _ := s.collectAdminDoctor(ctx, false)
	for _, result := range report.Results {
		if result.Status == doctor.StatusFail && !selfRestartIgnoresRow(result.ID) {
			st.mu.Lock()
			st.healthFailedAt = now
			st.mu.Unlock()
			return false
		}
	}
	return true
}

// selfRestartIgnoredRows are the rows root observes for this node, and the
// row that says whether that observation is fresh.
var selfRestartIgnoredRows = append(doctor.RootObservedIDs(), doctor.RootObservationID)

func selfRestartIgnoresRow(id string) bool { return slices.Contains(selfRestartIgnoredRows, id) }

func (s *Server) selfRestartLogger() *slog.Logger {
	if s.logger != nil {
		return s.logger
	}
	return slog.Default()
}

func (s *Server) logSelfRestartRefusal() {
	st := &s.admin.selfRestart
	st.mu.Lock()
	warned := st.markerWarned
	st.markerWarned = true
	st.mu.Unlock()
	if !warned {
		s.selfRestartLogger().Warn("settings self-restart skipped: its daily record cannot be written")
	}
}
