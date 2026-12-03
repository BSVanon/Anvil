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

	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

func TestAutoOnUsesLockAndClearsInstalling(t *testing.T) {
	deps, _, now := automaticTestDeps(t)
	marker := &autoInstalling{Release: "v3.7.1", From: "3.7.0", StartedAt: formatAutoTime(*now)}
	if err := writeAutoUpdateState(deps.paths.statePath, autoUpdateState{Installing: marker}, deps.scope); err != nil {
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

func TestAutoOffKeepsAndEnablesUnits(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	if _, err := enableAutomaticUpdates(defaultAutoUpdateDelay, deps); err != nil {
		t.Fatal(err)
	}
	if _, err := disableAutomaticUpdates(deps); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{autoServiceName, autoTimerName} {
		if _, err := os.Stat(filepath.Join(deps.paths.systemdDir, name)); err != nil {
			t.Fatalf("always-installed unit %s: %v", name, err)
		}
	}
	candidates, _ := readAutomaticPolicies(deps)
	if len(candidates) != 1 || candidates[0].Desired.Enabled {
		t.Fatalf("disabled candidates=%+v", candidates)
	}
}

func TestStatusDoesNotCallSystemdOrReadLegacyState(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	if err := os.MkdirAll(filepath.Dir(deps.paths.statePath), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(deps.paths.statePath, []byte("not json"), 0644); err != nil {
		t.Fatal(err)
	}
	calls := 0
	deps.systemctl = func(...string) (string, error) { calls++; return "manager unavailable", errors.New("exit 1") }
	status, err := automaticUpdateStatus(deps)
	if err != nil || status.Desired != nil || status.DesiredReason != updatepolicy.ReasonMissing {
		t.Fatalf("status=%+v err=%v", status, err)
	}
	if calls != 0 {
		t.Fatalf("status called systemd %d times", calls)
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

func TestStatusTextIncludesGenerationAndOutcome(t *testing.T) {
	status := updatepolicy.Status{Desired: &updatepolicy.Desired{Enabled: true, DelaySeconds: 86400, Generation: 4}, TimerInstalled: true,
		Observed: &updatepolicy.Observed{CheckedAt: 1795867200, Outcome: "waiting_delay", RunningVersion: "3.7.0", PerService: map[string]string{}}}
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
	if !strings.Contains(string(output), "Generation: 4") || !strings.Contains(string(output), "waiting_delay") {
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
	if err := writeAutoUpdateState(deps.paths.statePath, autoUpdateState{Failure: want}, deps.scope); err != nil {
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
			deps.upgrade = func(_ releaseTarget, _ bool, before func() error, _ func(func() error) error, _ func(string)) (upgradeApplyResult, error) {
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
			if err := writeAutoUpdateState(deps.paths.statePath, autoUpdateState{
				Failure:   failure,
				FirstSeen: autoFirstSeen{release.Target.tag: release.PublishedAt},
			}, deps.scope); err != nil {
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
	deps.upgrade = func(releaseTarget, bool, func() error, func(func() error) error, func(string)) (upgradeApplyResult, error) {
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
	deps.upgrade = func(releaseTarget, bool, func() error, func(func() error) error, func(string)) (upgradeApplyResult, error) {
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
