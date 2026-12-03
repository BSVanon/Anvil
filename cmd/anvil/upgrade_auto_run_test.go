package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	anvilrelease "github.com/BSVanon/Anvil/internal/release"
	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

func automaticTestDeps(t *testing.T) (autoUpdateDeps, *autoLatestRelease, *time.Time) {
	t.Helper()
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	release := &autoLatestRelease{
		Target:      releaseTarget{tag: "v3.7.1", binaryName: "anvil-linux-amd64", binaryURL: "tag/v3.7.1/anvil"},
		PublishedAt: formatAutoTime(now.Add(-25 * time.Hour)),
		ServerDate:  now,
	}
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	deps := autoUpdateDeps{
		paths: autoUpdatePaths{
			systemdDir:   filepath.Join(root, "systemd"),
			statePath:    filepath.Join(root, "state", "state.json"),
			lockPath:     filepath.Join(root, "upgrade.lock"),
			observedPath: filepath.Join(root, "run", "observed.json"),
		},
		scope:   updatepolicy.RootScope{Path: root, UID: os.Geteuid()},
		now:     func() time.Time { return now },
		current: "3.7.0",
		resolve: func() (autoLatestRelease, error) {
			release.ServerDate = now
			return *release, nil
		},
		inspect: func(releaseTarget) error { return nil },
		upgrade: func(_ releaseTarget, _ bool, before func() error, commit func(func() error) error, _ func(string)) (upgradeApplyResult, error) {
			if err := before(); err != nil {
				return upgradeApplyResult{}, err
			}
			if commit != nil {
				return upgradeApplyResult{}, commit(func() error { return nil })
			}
			return upgradeApplyResult{}, nil
		},
		lock:      func(string) (func(), bool, error) { return func() {}, true, nil },
		systemctl: func(...string) (string, error) { return "", nil },
		hasKeys:   func() error { return nil },
		owner:     nil,
		lookupUser: func(name string) (int, int, error) {
			if name != "anvil" {
				return 0, 0, fmt.Errorf("unexpected unit user %q", name)
			}
			return os.Geteuid(), os.Getegid(), nil
		},
	}
	if err := writeAutoUpdateState(deps.paths.statePath, autoUpdateState{
		FirstSeen: autoFirstSeen{release.Target.tag: release.PublishedAt},
	}, deps.scope); err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(root, "data")
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(deps.paths.systemdDir, 0755); err != nil {
		t.Fatal(err)
	}
	unit := renderUnit("a", root, dataDir, "/opt/anvil")
	if err := os.WriteFile(filepath.Join(deps.paths.systemdDir, "anvil-a.service"), []byte(unit), 0644); err != nil {
		t.Fatal(err)
	}
	deps.unitInfo = newFakeSystemd(deps.paths.systemdDir).unitInfo
	return deps, release, &now
}

func TestAutomaticVersionEligibility(t *testing.T) {
	tests := []struct {
		name, current, latest, result string
	}{
		{"equal is not newer", "3.7.0", "v3.7.0", "up_to_date"},
		{"older is not newer", "3.7.0", "v3.6.9", "up_to_date"},
		{"newer major is held", "3.7.0", "v4.0.0", "held_major"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deps, release, _ := automaticTestDeps(t)
			deps.current, release.Target.tag = tt.current, tt.latest
			called := false
			deps.upgrade = func(_ releaseTarget, _ bool, before func() error, _ func(func() error) error, _ func(string)) (upgradeApplyResult, error) {
				called = true
				return upgradeApplyResult{}, before()
			}
			if got := runAutomaticUpdate(defaultAutoUpdateDelay, deps); got.Result != tt.result {
				t.Fatalf("result = %s, want %s (%s)", got.Result, tt.result, got.Message)
			}
			if called {
				t.Fatal("ineligible release reached installer")
			}
		})
	}
}

func TestAutomaticRejectsNonStableLatestMetadata(t *testing.T) {
	tests := []struct {
		name string
		edit func(*autoLatestRelease)
	}{
		{"prerelease flag", func(r *autoLatestRelease) { r.Prerelease = true }},
		{"draft", func(r *autoLatestRelease) { r.Draft = true }},
		{"suffixed tag", func(r *autoLatestRelease) { r.Target.tag = "v3.7.1-rc1" }},
		{"tag without v", func(r *autoLatestRelease) { r.Target.tag = "3.7.1" }},
		{"tag with newline", func(r *autoLatestRelease) { r.Target.tag = "v3.7.1\n" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deps, release, _ := automaticTestDeps(t)
			tt.edit(release)
			if got := runAutomaticUpdate(defaultAutoUpdateDelay, deps); got.Result != "failed" {
				t.Fatalf("result = %s, want failed", got.Result)
			}
		})
	}
}

func TestAutomaticReleaseDelayAndPublishedAt(t *testing.T) {
	t.Run("inside delay waits", func(t *testing.T) {
		deps, release, now := automaticTestDeps(t)
		release.PublishedAt = formatAutoTime(now.Add(-23 * time.Hour))
		got := runAutomaticUpdate(24*time.Hour, deps)
		if got.Result != "waiting" || got.EligibleAt == nil {
			t.Fatalf("outcome = %+v", got)
		}
	})
	t.Run("past delay installs", func(t *testing.T) {
		deps, _, _ := automaticTestDeps(t)
		if got := runAutomaticUpdate(24*time.Hour, deps); got.Result != "installed" {
			t.Fatalf("outcome = %+v", got)
		}
	})
	t.Run("missing published_at fails", func(t *testing.T) {
		deps, release, _ := automaticTestDeps(t)
		release.PublishedAt = ""
		if got := runAutomaticUpdate(24*time.Hour, deps); got.Result != "failed" {
			t.Fatalf("outcome = %+v", got)
		}
	})
}

func TestAutomaticSignaturePrecheckFailuresDoNotDownloadBinary(t *testing.T) {
	tests := []error{
		errors.New("unsigned release"),
		anvilrelease.ErrBadSignature,
		anvilrelease.ErrUnknownSigner,
		anvilrelease.ErrNoTrustedKeys,
	}
	for _, signatureErr := range tests {
		t.Run(signatureErr.Error(), func(t *testing.T) {
			deps, _, _ := automaticTestDeps(t)
			deps.inspect = func(releaseTarget) error { return signatureErr }
			downloaded := false
			deps.upgrade = func(releaseTarget, bool, func() error, func(func() error) error, func(string)) (upgradeApplyResult, error) {
				downloaded = true
				return upgradeApplyResult{}, nil
			}
			got := runAutomaticUpdate(defaultAutoUpdateDelay, deps)
			if got.Result != "failed" || downloaded {
				t.Fatalf("outcome = %+v, binary downloaded = %v", got, downloaded)
			}
		})
	}
}

func TestAutomaticPinsExactTagAndDisallowsUnsigned(t *testing.T) {
	deps, release, _ := automaticTestDeps(t)
	var inspected, installed string
	allowUnsigned := true
	deps.inspect = func(target releaseTarget) error { inspected = target.tag; return nil }
	deps.upgrade = func(target releaseTarget, allow bool, before func() error, _ func(func() error) error, _ func(string)) (upgradeApplyResult, error) {
		installed, allowUnsigned = target.tag, allow
		return upgradeApplyResult{}, before()
	}
	got := runAutomaticUpdate(defaultAutoUpdateDelay, deps)
	if got.Result != "installed" || inspected != release.Target.tag || installed != release.Target.tag || allowUnsigned {
		t.Fatalf("outcome=%+v inspect=%q install=%q allowUnsigned=%v", got, inspected, installed, allowUnsigned)
	}
}

func TestAutomaticLockHeldIsBusy(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	deps.lock = func(string) (func(), bool, error) { return func() {}, false, nil }
	called := false
	deps.resolve = func() (autoLatestRelease, error) { called = true; return autoLatestRelease{}, nil }
	if got := runAutomaticUpdate(defaultAutoUpdateDelay, deps); got.Result != "busy" || called {
		t.Fatalf("outcome=%+v resolve called=%v", got, called)
	}
}

func TestAutomaticSkipListPersistsUntilNewerLatest(t *testing.T) {
	deps, release, now := automaticTestDeps(t)
	state := autoUpdateState{
		Version:         autoStateVersion,
		SkippedReleases: []autoSkippedRelease{{Release: release.Target.tag, Reason: "clean rollback", At: formatAutoTime(*now)}},
		FirstSeen:       autoFirstSeen{"v3.7.1": release.PublishedAt, "v3.7.2": release.PublishedAt},
	}
	if err := writeAutoUpdateState(deps.paths.statePath, state, deps.scope); err != nil {
		t.Fatal(err)
	}
	called := 0
	deps.upgrade = func(_ releaseTarget, _ bool, before func() error, _ func(func() error) error, _ func(string)) (upgradeApplyResult, error) {
		called++
		return upgradeApplyResult{}, before()
	}
	if got := runAutomaticUpdate(defaultAutoUpdateDelay, deps); got.Result != "skipped" || called != 0 {
		t.Fatalf("outcome=%+v calls=%d", got, called)
	}
	release.Target.tag = "v3.7.2"
	if got := runAutomaticUpdate(defaultAutoUpdateDelay, deps); got.Result != "installed" || called != 1 {
		t.Fatalf("outcome=%+v calls=%d", got, called)
	}
}

func TestAutomaticOutcomeClasses(t *testing.T) {
	tests := []struct {
		name, want string
		run        func() (upgradeApplyResult, error)
	}{
		{"help failure skipped", "skipped", func() (upgradeApplyResult, error) {
			return upgradeApplyResult{}, &newBinaryCheckError{errors.New("help failed")}
		}},
		{"clean rollback skipped", "skipped", func() (upgradeApplyResult, error) {
			return upgradeApplyResult{installBegan: true}, &cleanRollbackError{"rolled back cleanly"}
		}},
		{"preinstall failure retries", "failed", func() (upgradeApplyResult, error) { return upgradeApplyResult{}, errors.New("checksum failed") }},
		{"postinstall failure needs attention", "needs_attention", func() (upgradeApplyResult, error) {
			return upgradeApplyResult{installBegan: true}, errors.New("install failed")
		}},
		{"doctor warning", "installed_with_warnings", func() (upgradeApplyResult, error) { return upgradeApplyResult{doctorWarnings: true}, nil }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deps, _, _ := automaticTestDeps(t)
			deps.upgrade = func(_ releaseTarget, _ bool, before func() error, _ func(func() error) error, _ func(string)) (upgradeApplyResult, error) {
				result, err := tt.run()
				var binaryErr *newBinaryCheckError
				var rollbackErr *cleanRollbackError
				if err == nil || result.installBegan || errors.As(err, &binaryErr) || errors.As(err, &rollbackErr) {
					if markerErr := before(); markerErr != nil {
						return upgradeApplyResult{}, markerErr
					}
				}
				return result, err
			}
			if got := runAutomaticUpdate(defaultAutoUpdateDelay, deps); got.Result != tt.want {
				t.Fatalf("outcome=%+v want=%s", got, tt.want)
			}
		})
	}
}

func TestCleanRollbackReleaseIsRememberedAndNotRetried(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	calls := 0
	deps.upgrade = func(_ releaseTarget, _ bool, before func() error, _ func(func() error) error, _ func(string)) (upgradeApplyResult, error) {
		calls++
		if err := before(); err != nil {
			return upgradeApplyResult{}, err
		}
		return upgradeApplyResult{installBegan: true}, &cleanRollbackError{"rolled back and healthy"}
	}
	if got := runAutomaticUpdate(defaultAutoUpdateDelay, deps); got.Result != "skipped" {
		t.Fatalf("first outcome=%+v", got)
	}
	if got := runAutomaticUpdate(defaultAutoUpdateDelay, deps); got.Result != "skipped" || calls != 1 {
		t.Fatalf("second outcome=%+v installer calls=%d", got, calls)
	}
	state, err := readAutoUpdateState(deps.paths.statePath)
	if err != nil || len(state.SkippedReleases) != 1 {
		t.Fatalf("state=%+v err=%v", state, err)
	}
}

func TestNeedsAttentionBlocksUntilAutoOn(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	deps.upgrade = func(_ releaseTarget, _ bool, before func() error, _ func(func() error) error, _ func(string)) (upgradeApplyResult, error) {
		if err := before(); err != nil {
			return upgradeApplyResult{}, err
		}
		return upgradeApplyResult{installBegan: true}, errors.New("migration failed")
	}
	if got := runAutomaticUpdate(defaultAutoUpdateDelay, deps); got.Result != "needs_attention" {
		t.Fatalf("first=%+v", got)
	}
	called := false
	deps.resolve = func() (autoLatestRelease, error) { called = true; return autoLatestRelease{}, nil }
	if got := runAutomaticUpdate(defaultAutoUpdateDelay, deps); got.Result != "needs_attention" || called {
		t.Fatalf("blocked=%+v called=%v", got, called)
	}
	deps.resolve = func() (autoLatestRelease, error) {
		called = true
		now := deps.now()
		return autoLatestRelease{Target: releaseTarget{tag: "v3.7.2"}, PublishedAt: formatAutoTime(now.Add(-25 * time.Hour)), ServerDate: now}, nil
	}
	deps.upgrade = func(_ releaseTarget, _ bool, before func() error, _ func(func() error) error, _ func(string)) (upgradeApplyResult, error) {
		return upgradeApplyResult{}, before()
	}
	seedAutoFirstSeen(t, deps, "v3.7.2", deps.now().Add(-25*time.Hour))
	if _, err := enableAutomaticUpdates(defaultAutoUpdateDelay, deps); err != nil {
		t.Fatal(err)
	}
	if got := runAutomaticUpdate(defaultAutoUpdateDelay, deps); got.Result != "installed" || !called {
		t.Fatalf("after on=%+v called=%v", got, called)
	}
}

func TestAutomaticFailureBackoffTimingsAndNewReleaseReset(t *testing.T) {
	deps, release, now := automaticTestDeps(t)
	deps.now = func() time.Time { return *now }
	deps.upgrade = func(releaseTarget, bool, func() error, func(func() error) error, func(string)) (upgradeApplyResult, error) {
		return upgradeApplyResult{}, errors.New("download failed")
	}
	wants := []time.Duration{time.Hour, 2 * time.Hour, 4 * time.Hour, 8 * time.Hour, 16 * time.Hour, 24 * time.Hour}
	for i, wait := range wants {
		if got := runAutomaticUpdate(defaultAutoUpdateDelay, deps); got.Result != "failed" {
			t.Fatalf("failure %d=%+v", i+1, got)
		}
		state, err := readAutoUpdateState(deps.paths.statePath)
		if err != nil {
			t.Fatal(err)
		}
		next, err := time.Parse(time.RFC3339, state.Failure.NextTryAt)
		if err != nil {
			t.Fatal(err)
		}
		if next.Sub(*now) != wait {
			t.Fatalf("failure %d wait=%v want=%v", i+1, next.Sub(*now), wait)
		}
		*now = now.Add(wait / 2)
		if got := runAutomaticUpdate(defaultAutoUpdateDelay, deps); got.Result != "backing_off" {
			t.Fatalf("backoff %d=%+v", i+1, got)
		}
		*now = next
	}
	release.Target.tag = "v3.7.2"
	deps.upgrade = func(_ releaseTarget, _ bool, before func() error, _ func(func() error) error, _ func(string)) (upgradeApplyResult, error) {
		return upgradeApplyResult{}, before()
	}
	seedAutoFirstSeen(t, deps, release.Target.tag, deps.now().Add(-25*time.Hour))
	if got := runAutomaticUpdate(defaultAutoUpdateDelay, deps); got.Result != "installed" {
		t.Fatalf("new release=%+v", got)
	}
	state, _ := readAutoUpdateState(deps.paths.statePath)
	if state.Failure != nil {
		t.Fatalf("failure not reset: %+v", state.Failure)
	}
}

func seedAutoFirstSeen(t *testing.T, deps autoUpdateDeps, tag string, at time.Time) {
	t.Helper()
	state, err := readAutoUpdateState(deps.paths.statePath)
	if err != nil {
		t.Fatal(err)
	}
	if state.FirstSeen == nil {
		state.FirstSeen = autoFirstSeen{}
	}
	state.FirstSeen[tag] = formatAutoTime(at)
	if err := writeAutoUpdateState(deps.paths.statePath, state, deps.scope); err != nil {
		t.Fatal(err)
	}
}

func TestAutomaticRunSummary(t *testing.T) {
	when := time.Date(2026, 11, 29, 16, 0, 0, 0, time.UTC)
	got := autoRunSummary(autoRunResult{Result: "waiting", Release: "v3.7.1", EligibleAt: &when})
	want := "automatic update: waiting: v3.7.1 can be installed after 2026-11-29T16:00:00Z"
	if got != want {
		t.Fatalf("summary=%q want=%q", got, want)
	}
}
