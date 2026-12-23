package api

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config/settings"
	"github.com/BSVanon/Anvil/internal/doctor"
)

// selfRestartFixture is a server with a fake clock and a fake restart, so the
// self-restart rule can be driven minute by minute.
type selfRestartFixture struct {
	t       *testing.T
	srv     *Server
	store   *settings.Store
	dataDir string
	mu      sync.Mutex
	now     time.Time
	keys    []string
	local   []doctor.Result
	locked  bool
	started time.Time
	restart chan struct{}
}

type selfRestartOptions struct {
	hour    *int
	dataDir string
	started time.Time
}

func hourPtr(hour int) *int { return &hour }

func utc(day, hour, minute int) time.Time {
	return time.Date(2026, 12, day, hour, minute, 0, 0, time.UTC)
}

func newSelfRestartFixture(t *testing.T, opts selfRestartOptions) *selfRestartFixture {
	t.Helper()
	settingsStore, _, dataDir := newAdminSettingsStore(t, nil, "", "")
	if opts.dataDir != "" {
		dataDir = opts.dataDir
	}
	f := &selfRestartFixture{
		t: t, store: settingsStore, dataDir: dataDir, now: utc(22, 12, 0), keys: []string{"content.serve"},
		started: opts.started, restart: make(chan struct{}, 4),
	}
	if f.started.IsZero() {
		f.started = utc(20, 0, 0) // up for days
	}
	f.srv = testServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.Admin.Settings = settingsStore
		cfg.Admin.DataDir = dataDir
		cfg.Admin.SettingsOverlayFile = filepath.Join(dataDir, "settings.toml")
		cfg.Admin.SettingsRestartHour = opts.hour
		cfg.Admin.StartedAt = f.started
		cfg.Admin.Now = func() time.Time { f.mu.Lock(); defer f.mu.Unlock(); return f.now }
		cfg.Admin.RestartNeededKeys = func() []string { f.mu.Lock(); defer f.mu.Unlock(); return f.keys }
		cfg.Admin.UpgradeInProgress = func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.locked }
		cfg.Admin.DoctorLocalResults = func(context.Context) []doctor.Result {
			f.mu.Lock()
			defer f.mu.Unlock()
			return append([]doctor.Result(nil), f.local...)
		}
		cfg.Admin.Restart = func() { f.restart <- struct{}{} }
	})
	return f
}

func (f *selfRestartFixture) at(now time.Time) {
	f.mu.Lock()
	f.now = now
	f.mu.Unlock()
}

func (f *selfRestartFixture) setKeys(keys ...string) {
	f.mu.Lock()
	f.keys = keys
	f.mu.Unlock()
}

func (f *selfRestartFixture) setUpgrade(locked bool) {
	f.mu.Lock()
	f.locked = locked
	f.mu.Unlock()
}

func (f *selfRestartFixture) setLocal(results ...doctor.Result) {
	f.mu.Lock()
	f.local = results
	f.mu.Unlock()
}

func (f *selfRestartFixture) tick() bool { return f.srv.SelfRestartTick(context.Background()) }

func (f *selfRestartFixture) awaitRestart() {
	f.t.Helper()
	select {
	case <-f.restart:
	case <-time.After(3 * time.Second):
		f.t.Fatal("the restart path was not called")
	}
}

func (f *selfRestartFixture) assertNoRestart(why string) {
	f.t.Helper()
	if f.tick() {
		f.t.Fatalf("restarted, but %s", why)
	}
	if f.srv.admin.restartPending.Load() {
		f.t.Fatalf("restart pending, but %s", why)
	}
}

func TestSelfRestartRunsOnceInTheConfiguredHour(t *testing.T) {
	f := newSelfRestartFixture(t, selfRestartOptions{hour: hourPtr(3)})
	f.at(utc(23, 3, 0))
	if !f.tick() {
		t.Fatal("no restart at the first minute of the hour with settings waiting")
	}
	f.awaitRestart()
	if !f.srv.admin.restartPending.Load() {
		t.Fatal("restart_pending is not set: the restart did not go through the POST /admin/restart path")
	}
	if _, err := os.Stat(filepath.Join(f.dataDir, selfRestartRecordFile)); err != nil {
		t.Fatalf("the daily record was not written: %v", err)
	}
	f.at(utc(23, 3, 30))
	if f.tick() {
		t.Fatal("restarted twice")
	}
	select {
	case <-f.restart:
		t.Fatal("the restart path ran twice")
	case <-time.After(150 * time.Millisecond):
	}
}

func TestSelfRestartOffWhenHourUnset(t *testing.T) {
	f := newSelfRestartFixture(t, selfRestartOptions{})
	for hour := 0; hour < 24; hour++ {
		f.at(utc(23, hour, 0))
		f.assertNoRestart("no hour is set")
	}
}

func TestSelfRestartOnlyInsideTheUTCHour(t *testing.T) {
	f := newSelfRestartFixture(t, selfRestartOptions{hour: hourPtr(3)})
	for _, now := range []time.Time{utc(23, 2, 59), utc(23, 4, 0), utc(23, 15, 0)} {
		f.at(now)
		f.assertNoRestart("it is " + now.Format("15:04") + " UTC, outside hour 3")
	}
	f.at(utc(23, 3, 59))
	if !f.tick() {
		t.Fatal("no restart at the last minute of the hour")
	}
	f.awaitRestart()
}

func TestSelfRestartHourZeroIsMidnightUTC(t *testing.T) {
	f := newSelfRestartFixture(t, selfRestartOptions{hour: hourPtr(0)})
	f.at(utc(23, 12, 0))
	f.assertNoRestart("hour 0 is midnight, not noon")
	f.at(utc(24, 0, 5))
	if !f.tick() {
		t.Fatal("no restart at 00:05 UTC with hour 0")
	}
	f.awaitRestart()
}

func TestSelfRestartNeedsSettingsWaiting(t *testing.T) {
	f := newSelfRestartFixture(t, selfRestartOptions{hour: hourPtr(3)})
	f.setKeys()
	f.at(utc(23, 3, 10))
	f.assertNoRestart("restart_needed_keys is empty")
	f.setKeys("content.serve")
	if !f.tick() {
		t.Fatal("no restart once a setting waits")
	}
	f.awaitRestart()
}

func TestSelfRestartNeedsAHealthyNode(t *testing.T) {
	f := newSelfRestartFixture(t, selfRestartOptions{hour: hourPtr(3)})
	f.setLocal(doctor.Result{ID: "api.reachable", Status: doctor.StatusFail, Summary: "fixture"})
	f.at(utc(23, 3, 0))
	f.assertNoRestart("a doctor row fails")
	f.setLocal()
	f.at(utc(23, 3, 2))
	f.assertNoRestart("the failed check is not repeated for five minutes")
	f.at(utc(23, 3, 6))
	if !f.tick() {
		t.Fatal("no restart after the node recovered and the retry time passed")
	}
	f.awaitRestart()
}

func TestSelfRestartIgnoresWarnings(t *testing.T) {
	f := newSelfRestartFixture(t, selfRestartOptions{hour: hourPtr(3)})
	f.setLocal(doctor.Result{ID: "api.cors", Status: doctor.StatusWarn, Summary: "fixture"})
	f.at(utc(23, 3, 0))
	if !f.tick() {
		t.Fatal("a warning blocked the restart")
	}
	f.awaitRestart()
}

func TestSelfRestartSkipsWhenTheNodeStartedInTheLastHour(t *testing.T) {
	// The OS rebooted at 03:20 and the daemon came up with it: the waiting
	// settings are applied or new ones arrived since, and either way a second
	// restart inside the hour is refused.
	f := newSelfRestartFixture(t, selfRestartOptions{hour: hourPtr(3), started: utc(23, 3, 20)})
	f.at(utc(23, 3, 30))
	f.assertNoRestart("the node started ten minutes ago")
	f.at(utc(23, 3, 59))
	f.assertNoRestart("the node started 39 minutes ago")
	// A start before the hour still counts for a full hour.
	g := newSelfRestartFixture(t, selfRestartOptions{hour: hourPtr(3), started: utc(23, 2, 40)})
	g.at(utc(23, 3, 10))
	g.assertNoRestart("the node started 30 minutes ago")
	g.at(utc(23, 3, 41))
	if !g.tick() {
		t.Fatal("no restart once the node had been up for an hour")
	}
	g.awaitRestart()
}

func TestSelfRestartSkipsDuringAnUpgrade(t *testing.T) {
	f := newSelfRestartFixture(t, selfRestartOptions{hour: hourPtr(3)})
	f.setUpgrade(true)
	f.at(utc(23, 3, 0))
	f.assertNoRestart("an upgrade holds the lock")
	f.setUpgrade(false)
	f.at(utc(23, 3, 1))
	if !f.tick() {
		t.Fatal("no restart after the upgrade finished")
	}
	f.awaitRestart()
}

func TestSelfRestartSkipsWhileARestartIsAlreadyPending(t *testing.T) {
	f := newSelfRestartFixture(t, selfRestartOptions{hour: hourPtr(3)})
	response := tokenAdminRequest(f.srv, "POST", "/admin/restart", "test-token", "")
	if response.Code != 202 {
		t.Fatalf("POST /admin/restart = %d", response.Code)
	}
	f.awaitRestart()
	f.at(utc(23, 3, 5))
	if f.tick() {
		t.Fatal("restarted while a restart was already under way")
	}
	select {
	case <-f.restart:
		t.Fatal("the restart path ran a second time")
	case <-time.After(150 * time.Millisecond):
	}
}

func TestSelfRestartAtMostOncePerDayAcrossTheRestart(t *testing.T) {
	dataDir := t.TempDir()
	first := newSelfRestartFixture(t, selfRestartOptions{hour: hourPtr(3), dataDir: dataDir})
	first.at(utc(23, 3, 5))
	if !first.tick() {
		t.Fatal("first restart did not run")
	}
	first.awaitRestart()

	// The restarted daemon is a new process on the same data directory. Pretend
	// its start was long ago, so only the daily record can stop it.
	second := newSelfRestartFixture(t, selfRestartOptions{hour: hourPtr(3), dataDir: dataDir, started: utc(22, 0, 0)})
	second.at(utc(23, 3, 50))
	second.assertNoRestart("a self-restart already ran today (UTC)")
	second.at(utc(24, 3, 10))
	if !second.tick() {
		t.Fatal("no restart the next day")
	}
	second.awaitRestart()
}

func TestSelfRestartRefusesWhenTheDailyRecordCannotBeWritten(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "missing", "dir")
	f := newSelfRestartFixture(t, selfRestartOptions{hour: hourPtr(3), dataDir: dataDir})
	f.at(utc(23, 3, 5))
	f.assertNoRestart("its record cannot be written")
}

func TestSelfRestartRecordIgnoresGarbageAndTheFarFuture(t *testing.T) {
	dataDir := t.TempDir()
	path := filepath.Join(dataDir, selfRestartRecordFile)
	for _, content := range []string{"not json", `{"at":"yesterday"}`, `{"at":"2099-01-01T00:00:00Z"}`, strings.Repeat("x", 4096)} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		f := newSelfRestartFixture(t, selfRestartOptions{hour: hourPtr(3), dataDir: dataDir})
		f.at(utc(23, 3, 5))
		if !f.tick() {
			t.Fatalf("record %.20q blocked the restart", content)
		}
		f.awaitRestart()
	}
}
