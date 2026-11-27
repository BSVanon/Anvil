package main

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAutoOnUsesLockAndClearsInstalling(t *testing.T) {
	deps, _, now := automaticTestDeps(t)
	marker := &autoInstalling{Release: "v3.7.1", From: "3.7.0", StartedAt: formatAutoTime(*now)}
	if err := writeAutoUpdateState(deps.paths.statePath, autoUpdateState{Installing: marker}, nil); err != nil {
		t.Fatal(err)
	}
	deps.lock = func(string) (func(), bool, error) { return func() {}, false, nil }
	if _, err := enableAutomaticUpdates(defaultAutoUpdateDelay, deps); err == nil || !strings.Contains(err.Error(), "upgrade is running") {
		t.Fatalf("busy auto on error=%v", err)
	}
	state, err := readAutoUpdateState(deps.paths.statePath)
	if err != nil || state.Installing == nil {
		t.Fatalf("busy auto on changed marker: %+v err=%v", state, err)
	}
	deps.lock = func(string) (func(), bool, error) { return func() {}, true, nil }
	result, err := enableAutomaticUpdates(defaultAutoUpdateDelay, deps)
	if err != nil || result.ClearedInstalling != "v3.7.1" {
		t.Fatalf("enable result=%+v err=%v", result, err)
	}
	state, err = readAutoUpdateState(deps.paths.statePath)
	if err != nil || state.Installing != nil {
		t.Fatalf("marker not cleared: %+v err=%v", state.Installing, err)
	}
}

func TestAutoOnQuarantinesCorruptState(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	if err := os.MkdirAll(filepath.Dir(deps.paths.statePath), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(deps.paths.statePath, []byte("{broken"), 0644); err != nil {
		t.Fatal(err)
	}
	result, err := enableAutomaticUpdates(defaultAutoUpdateDelay, deps)
	if err != nil || result.QuarantinedState == "" {
		t.Fatalf("enable result=%+v err=%v", result, err)
	}
	if _, err := os.Stat(result.QuarantinedState); err != nil {
		t.Fatalf("quarantine missing: %v", err)
	}
	if _, err := readAutoUpdateState(deps.paths.statePath); err != nil {
		t.Fatalf("fresh state unreadable: %v", err)
	}
}

func TestAutoOffPropagatesAndConfirmsSystemctlState(t *testing.T) {
	makeUnits := func(t *testing.T, deps autoUpdateDeps) {
		t.Helper()
		if err := os.MkdirAll(deps.paths.systemdDir, 0755); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{autoServiceName, autoTimerName} {
			if err := os.WriteFile(filepath.Join(deps.paths.systemdDir, name), []byte("unit"), 0644); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Run("disable failure", func(t *testing.T) {
		deps, _, _ := automaticTestDeps(t)
		makeUnits(t, deps)
		deps.systemctl = func(args ...string) (string, error) {
			if args[0] == "disable" {
				return "permission denied", errors.New("exit 1")
			}
			return "inactive", nil
		}
		if _, err := disableAutomaticUpdates(deps); err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Fatalf("disable error=%v", err)
		}
	})
	t.Run("confirmation failure", func(t *testing.T) {
		deps, _, _ := automaticTestDeps(t)
		makeUnits(t, deps)
		deps.systemctl = func(args ...string) (string, error) {
			if args[0] == "is-active" && args[1] == autoTimerName {
				return "active", nil
			}
			return "", nil
		}
		if _, err := disableAutomaticUpdates(deps); err == nil || !strings.Contains(err.Error(), "still active") {
			t.Fatalf("confirmation error=%v", err)
		}
	})
	t.Run("missing unit is idempotent", func(t *testing.T) {
		deps, _, _ := automaticTestDeps(t)
		deps.systemctl = func(args ...string) (string, error) {
			switch args[0] {
			case "disable":
				return "Unit anvil_upgrade.timer not loaded", errors.New("exit 1")
			case "is-active":
				return "inactive", errors.New("exit 3")
			case "is-enabled":
				return "not-found", errors.New("exit 1")
			default:
				return "", nil
			}
		}
		if _, err := disableAutomaticUpdates(deps); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("removed units on older systemd", func(t *testing.T) {
		deps, _, _ := automaticTestDeps(t)
		makeUnits(t, deps)
		deps.systemctl = func(args ...string) (string, error) {
			switch args[0] {
			case "is-active":
				return "inactive", errors.New("exit 3")
			case "is-enabled":
				return "Failed to get unit file state for anvil_upgrade.timer: No such file or directory", errors.New("exit 1")
			default:
				return "", nil
			}
		}
		if _, err := disableAutomaticUpdates(deps); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("a manager failure is not a missing unit", func(t *testing.T) {
		busFailure := "Failed to connect to bus: No such file or directory"
		for _, failing := range []string{"disable", "confirm"} {
			deps, _, _ := automaticTestDeps(t)
			makeUnits(t, deps)
			deps.systemctl = func(args ...string) (string, error) {
				switch {
				case args[0] == "disable" && failing == "disable":
					return busFailure, errors.New("exit 1")
				case args[0] == "disable":
					return "Failed to get unit file state for anvil_upgrade.timer: No such file or directory", errors.New("exit 1")
				case args[0] == "daemon-reload", strings.Join(args, " ") == "is-active "+autoServiceName:
					return "", nil
				default:
					return busFailure, errors.New("exit 1")
				}
			}
			if _, err := disableAutomaticUpdates(deps); err == nil {
				t.Fatalf("%s: auto off reported success without confirming the timer", failing)
			}
		}
	})
	t.Run("partial removal names remaining files", func(t *testing.T) {
		deps, _, _ := automaticTestDeps(t)
		servicePath := filepath.Join(deps.paths.systemdDir, autoServiceName)
		if err := os.MkdirAll(filepath.Join(servicePath, "keeps-directory-nonempty"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(deps.paths.systemdDir, autoTimerName), []byte("unit"), 0644); err != nil {
			t.Fatal(err)
		}
		deps.systemctl = func(...string) (string, error) { return "", nil }
		_, err := disableAutomaticUpdates(deps)
		if err == nil || !strings.Contains(err.Error(), autoServiceName) || !strings.Contains(err.Error(), "running this command again is safe") {
			t.Fatalf("partial removal error=%v", err)
		}
	})
}

func TestStatusReportsStateAndTimerErrors(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	if err := os.MkdirAll(filepath.Dir(deps.paths.statePath), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(deps.paths.statePath, []byte("not json"), 0644); err != nil {
		t.Fatal(err)
	}
	deps.systemctl = func(...string) (string, error) { return "manager unavailable", errors.New("exit 1") }
	status, err := automaticUpdateStatus(deps)
	if err != nil || status.StateError == nil || !strings.Contains(*status.StateError, deps.paths.statePath) {
		t.Fatalf("status=%+v err=%v", status, err)
	}
	if status.TimerError == nil || status.Enabled != nil || status.NextRun != nil {
		t.Fatalf("timer status=%+v", status)
	}
}

func TestStatusParsesDefaultSystemdTimestampWithoutUnixOption(t *testing.T) {
	parsed := parseSystemdNextRun("Sat 2026-11-28 14:05:06 UTC")
	if parsed == nil || *parsed != "2026-11-28T14:05:06Z" {
		t.Fatalf("parsed timestamp=%v", parsed)
	}
	source, err := os.ReadFile("upgrade_auto_status.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(source), "--timestamp=unix") {
		t.Fatal("status still requests systemd's newer unix timestamp format")
	}
}

func TestStatusTextIncludesReleaseAndEligibility(t *testing.T) {
	eligible := "2026-11-29T12:00:00Z"
	status := autoStatus{LastRun: &autoLastRun{
		At: "2026-11-28T12:00:00Z", Result: "waiting", Release: "v3.7.1", EligibleAt: &eligible, Message: "delay",
	}}
	readEnd, writeEnd, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	original := os.Stdout
	os.Stdout = writeEnd
	printAutomaticUpdateStatus(status, false)
	_ = writeEnd.Close()
	os.Stdout = original
	output, err := io.ReadAll(readEnd)
	_ = readEnd.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(output), "release v3.7.1") || !strings.Contains(string(output), "eligible at "+eligible) {
		t.Fatalf("status output=%q", output)
	}
}

func TestSharedMetadataRequiresAutomaticPresenceFields(t *testing.T) {
	response := "{\"tag_name\":\"v3.7.1\",\"published_at\":\"2026-11-26T12:00:00Z\",\"draft\":false}"
	client := &http.Client{Transport: upgradeRoundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK, Status: "200 OK", Header: http.Header{"Date": []string{"Thu, 26 Nov 2026 12:00:00 GMT"}},
			Body: io.NopCloser(strings.NewReader(response)),
		}, nil
	})}
	if _, err := resolveLatestAutoReleaseAt("https://api.test/latest", "https://download.test", "anvil", client); err == nil || !strings.Contains(err.Error(), "missing prerelease") {
		t.Fatalf("automatic resolver error=%v", err)
	}
	if target, err := resolveReleaseAt("latest", "anvil", "https://api.test/latest", "https://download.test", client); err != nil || target.tag != "v3.7.1" {
		t.Fatalf("manual target=%+v err=%v", target, err)
	}
}

func TestInvalidMetadataTagIsQuotedEverywhere(t *testing.T) {
	deps, release, _ := automaticTestDeps(t)
	release.Target.tag = "v3.7.1\nforged journal line"
	got := runAutomaticUpdate(defaultAutoUpdateDelay, deps)
	if got.Result != "failed" || strings.Contains(got.Release, "\n") || !strings.HasPrefix(got.Release, `"`) {
		t.Fatalf("unsafe result=%+v", got)
	}
	state, err := readAutoUpdateState(deps.paths.statePath)
	if err != nil || state.LastRun == nil || strings.Contains(state.LastRun.Release, "\n") {
		t.Fatalf("unsafe state=%+v err=%v", state.LastRun, err)
	}
}

func TestResolverFailurePreservesReleaseFailureState(t *testing.T) {
	deps, _, now := automaticTestDeps(t)
	want := &autoFailureState{Release: "v3.7.1", Count: 4, NextTryAt: formatAutoTime(now.Add(time.Hour))}
	if err := writeAutoUpdateState(deps.paths.statePath, autoUpdateState{Failure: want}, nil); err != nil {
		t.Fatal(err)
	}
	deps.resolve = func() (autoLatestRelease, error) { return autoLatestRelease{}, errors.New("API offline") }
	got := runAutomaticUpdate(defaultAutoUpdateDelay, deps)
	state, err := readAutoUpdateState(deps.paths.statePath)
	if got.Result != "failed" || err != nil || state.Failure == nil || state.Failure.Count != want.Count || state.LastRun == nil {
		t.Fatalf("outcome=%+v state=%+v err=%v", got, state, err)
	}
}

func TestSuccessfulOutcomesClearFailureState(t *testing.T) {
	for _, test := range []struct {
		name    string
		result  string
		prepare func(autoUpdateDeps, *autoLatestRelease) autoUpdateDeps
	}{
		{name: "up to date", result: "up_to_date", prepare: func(deps autoUpdateDeps, release *autoLatestRelease) autoUpdateDeps {
			release.Target.tag = "v3.7.0"
			return deps
		}},
		{name: "installed", result: "installed", prepare: func(deps autoUpdateDeps, _ *autoLatestRelease) autoUpdateDeps { return deps }},
		{name: "installed with warnings", result: "installed_with_warnings", prepare: func(deps autoUpdateDeps, _ *autoLatestRelease) autoUpdateDeps {
			deps.upgrade = func(_ releaseTarget, _ bool, before func() error, _ func(string)) (upgradeApplyResult, error) {
				if err := before(); err != nil {
					return upgradeApplyResult{}, err
				}
				return upgradeApplyResult{warnings: true}, nil
			}
			return deps
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			deps, release, now := automaticTestDeps(t)
			deps = test.prepare(deps, release)
			failure := &autoFailureState{Release: release.Target.tag, Count: 3, NextTryAt: formatAutoTime(now.Add(-time.Minute))}
			if err := writeAutoUpdateState(deps.paths.statePath, autoUpdateState{Failure: failure}, nil); err != nil {
				t.Fatal(err)
			}
			if got := runAutomaticUpdate(defaultAutoUpdateDelay, deps); got.Result != test.result {
				t.Fatalf("outcome=%+v", got)
			}
			state, err := readAutoUpdateState(deps.paths.statePath)
			if err != nil || state.Failure != nil {
				t.Fatalf("failure=%+v err=%v", state.Failure, err)
			}
		})
	}
}

func TestClockSkewFailsBeforePreflight(t *testing.T) {
	deps, release, _ := automaticTestDeps(t)
	bad := *release
	bad.ServerDate = deps.now().Add(-2 * time.Hour)
	deps.resolve = func() (autoLatestRelease, error) { return bad, nil }
	preflight := false
	deps.preflight = func() error { preflight = true; return nil }
	got := runAutomaticUpdate(defaultAutoUpdateDelay, deps)
	if got.Result != "failed" || !strings.Contains(got.Message, "clock differs") || preflight {
		t.Fatalf("outcome=%+v preflight=%v", got, preflight)
	}
}

func TestFailureBackoffUsesFreshEventTime(t *testing.T) {
	deps, release, _ := automaticTestDeps(t)
	decision := deps.now()
	release.ServerDate = decision
	calls := 0
	deps.now = func() time.Time {
		calls++
		if calls == 1 {
			return decision
		}
		return decision.Add(40 * time.Minute)
	}
	deps.resolve = func() (autoLatestRelease, error) { return *release, nil }
	deps.upgrade = func(releaseTarget, bool, func() error, func(string)) (upgradeApplyResult, error) {
		return upgradeApplyResult{}, errors.New("download failed")
	}
	if got := runAutomaticUpdate(defaultAutoUpdateDelay, deps); got.Result != "failed" {
		t.Fatalf("outcome=%+v", got)
	}
	state, err := readAutoUpdateState(deps.paths.statePath)
	if err != nil {
		t.Fatal(err)
	}
	wantEvent := formatAutoTime(decision.Add(40 * time.Minute))
	if state.LastRun.At != wantEvent || state.Failure.NextTryAt != formatAutoTime(decision.Add(100*time.Minute)) {
		t.Fatalf("last=%s next=%s", state.LastRun.At, state.Failure.NextTryAt)
	}
}

func TestAutomaticHealthPreflightStopsBeforeBinaryDownload(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	deps.preflight = func() error { return errors.New("anvil-c config unreadable") }
	downloaded := false
	deps.upgrade = func(releaseTarget, bool, func() error, func(string)) (upgradeApplyResult, error) {
		downloaded = true
		return upgradeApplyResult{}, nil
	}
	got := runAutomaticUpdate(defaultAutoUpdateDelay, deps)
	if got.Result != "failed" || downloaded {
		t.Fatalf("outcome=%+v downloaded=%v", got, downloaded)
	}
}

func TestAutomaticHealthPreflightRequiresEnumerationAndEveryConfig(t *testing.T) {
	if err := automaticUpgradePreflight(t.TempDir(), func() ([]string, error) {
		return nil, errors.New("systemctl unavailable")
	}); err == nil || !strings.Contains(err.Error(), "enumerate") {
		t.Fatalf("enumeration error=%v", err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "anvil-c.service"), []byte("[Service]\nExecStart=/opt/anvil/anvil -config /missing/node.toml\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := automaticUpgradePreflight(dir, func() ([]string, error) { return []string{"anvil-c"}, nil }); err == nil || !strings.Contains(err.Error(), "anvil-c") {
		t.Fatalf("config error=%v", err)
	}
}
