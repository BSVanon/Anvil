package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

func TestDoctorUpgradeAdviceByResult(t *testing.T) {
	deps, release, now := automaticTestDeps(t)
	migrateDoctorTestUpdatePolicy(t, deps)
	observed := readDoctorUpdateObservation()
	probeTag := release.Target.tag
	srv := serveDoctorUpgradeTest(t, deps, filepath.Join(deps.scope.Path, "data"), &probeTag)

	const manual = "run: sudo anvil upgrade"
	const next = "installs automatically at the next timer run"
	eligible := formatAutoTime(now.Add(12 * time.Hour))
	after := "installs automatically after " + eligible
	tests := []struct {
		name, result, eligible, advice string
		disabled, probeUnavailable     bool
		stale, differentRelease        bool
	}{
		{name: "waiting_delay", result: "waiting_delay", advice: next},
		{name: "waiting", result: "waiting", eligible: eligible, advice: after},
		{name: "waiting with no eligibility", result: "waiting", advice: next},
		{name: "waiting with probe unavailable", result: "waiting", eligible: eligible, probeUnavailable: true, advice: after},
		{name: "waiting with policy off", result: "waiting", disabled: true, advice: manual},
		{name: "stale wait", result: "waiting", stale: true, advice: manual},
		{name: "waiting for a different release", result: "waiting", differentRelease: true, advice: manual},
		{name: "off", result: "off", disabled: true, advice: manual},
		{name: "failed", result: "failed", advice: manual},
		{name: "backing_off", result: "backing_off", advice: manual},
		{name: "needs_attention", result: "needs_attention", advice: manual},
		{name: "skipped", result: "skipped", advice: manual},
		{name: "held_major", result: "held_major", advice: manual},
		{name: "installed with newer release available", result: "installed", advice: manual},
		{name: "up_to_date with newer release available", result: "up_to_date", advice: manual},
		{name: "legacy waiting_delay", advice: manual},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			probeTag = release.Target.tag
			if tc.probeUnavailable {
				probeTag = ""
			}
			observation := updatepolicy.Observed{
				CheckedAt: now.Unix(), Outcome: "waiting_delay", PerService: map[string]string{},
				Effective: observed.Effective, LatestVersion: release.Target.tag,
				Result: tc.result, EligibleAt: tc.eligible, Message: updatepolicy.ObservedMessage(tc.result),
			}
			observation.Effective.Enabled = !tc.disabled
			if tc.stale {
				observation.CheckedAt = now.Add(-2 * time.Hour).Unix()
			}
			if tc.differentRelease {
				observation.LatestVersion = deps.current
			}
			if err := deps.scope.WriteObserved(deps.paths.observedPath, observation); err != nil {
				t.Fatal(err)
			}
			assertDoctorUpgradeAdvice(t, srv, deps, probeTag, release.Target.tag, tc.advice)
		})
	}
}

func TestDoctorUpgradeAdviceAfterPolicyOff(t *testing.T) {
	for _, method := range []string{"cli", "patch"} {
		t.Run(method, func(t *testing.T) {
			deps, release, _ := automaticTestDeps(t)
			dataDir := filepath.Join(deps.scope.Path, "data")
			otherData := filepath.Join(deps.scope.Path, "data-b")
			addAutoTestUnit(t, deps.paths.systemdDir, "anvil-b", otherData)
			migrateDoctorTestUpdatePolicy(t, deps)
			tag := release.Target.tag
			srv := serveDoctorUpgradeTest(t, deps, dataDir, &tag)
			if result := automaticPolicyRun(nil, deps); result.Result != "waiting" {
				t.Fatalf("policy run = %+v, want waiting", result)
			}
			before := readDoctorUpdateObservation()
			if before == nil || before.Effective.SourceService != "anvil-a" {
				t.Fatalf("observation = %+v, want anvil-a policy", before)
			}
			assertDoctorUpgradeAdvice(t, srv, deps, tag, tag, "installs automatically after "+before.EligibleAt)
			if method == "cli" {
				// Exercise the command's off implementation without requiring test root.
				if _, err := disableAutomaticUpdates(deps); err != nil {
					t.Fatal(err)
				}
			} else {
				// A sibling's PATCH wins the host policy while this node stays enabled.
				sibling := serveDoctorUpgradeTest(t, deps, otherData, &tag)
				r := httptest.NewRequest(http.MethodPatch, "/admin/upgrade", strings.NewReader(`{"enabled":false}`))
				r.Header.Set("X-Anvil-Auth", "test-token")
				r.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				sibling.Handler().ServeHTTP(w, r)
				if w.Code != http.StatusOK {
					t.Fatalf("PATCH /admin/upgrade = %d: %s", w.Code, w.Body)
				}
			}
			after := readDoctorUpdateObservation()
			if after == nil || !after.Effective.Enabled || after.Result != "waiting" {
				t.Fatalf("observation after off = %+v, want the old enabled wait", after)
			}
			assertDoctorUpgradeAdvice(t, srv, deps, tag, tag, "run: sudo anvil upgrade")
		})
	}
}

func TestDoctorUpgradeAdviceAfterMigrationAndMajorHold(t *testing.T) {
	deps, release, _ := automaticTestDeps(t)
	migrateDoctorTestUpdatePolicy(t, deps)
	release.Target.tag = "v4.0.0"
	probe := release.Target.tag
	srv := serveDoctorUpgradeTest(t, deps, filepath.Join(deps.scope.Path, "data"), &probe)
	const manual = "run: sudo anvil upgrade"

	observed := readDoctorUpdateObservation()
	if observed == nil || observed.Result != "waiting_delay" || observed.LatestVersion != "" {
		t.Fatalf("migration observation = %+v, want waiting_delay without a candidate", observed)
	}
	assertDoctorUpgradeAdvice(t, srv, deps, probe, release.Target.tag, manual)
	// A matching candidate still needs manual action across a major boundary.
	observed.LatestVersion = release.Target.tag
	if err := deps.scope.WriteObserved(deps.paths.observedPath, *observed); err != nil {
		t.Fatal(err)
	}
	assertDoctorUpgradeAdvice(t, srv, deps, probe, release.Target.tag, manual)

	if result := automaticPolicyRun(nil, deps); result.Result != "held_major" {
		t.Fatalf("policy run = %+v, want held_major", result)
	}
	probe = ""
	assertDoctorUpgradeAdvice(t, srv, deps, probe, release.Target.tag, manual)
	probe = "v" + deps.current
	assertDoctorUpgradeAdvice(t, srv, deps, probe, release.Target.tag, manual)
	// A held release still needs manual action after the waiting window expires.
	observed = readDoctorUpdateObservation()
	if observed == nil || observed.Result != "held_major" {
		t.Fatalf("observation = %+v, want held_major", observed)
	}
	observed.CheckedAt -= int64((2 * time.Hour) / time.Second)
	if err := deps.scope.WriteObserved(deps.paths.observedPath, *observed); err != nil {
		t.Fatal(err)
	}
	assertDoctorUpgradeAdvice(t, srv, deps, probe, release.Target.tag, manual)
}

func TestDoctorUpgradeAdviceForPersistedSkipDuringDelay(t *testing.T) {
	deps, release, now := automaticTestDeps(t)
	state, err := readAutoUpdateState(deps.paths.statePath, deps.scope)
	if err != nil {
		t.Fatal(err)
	}
	rememberSkipped(&state, release.Target.tag, "clean rollback", *now)
	if err := writeAutoState(deps, state); err != nil {
		t.Fatal(err)
	}
	// The persisted skip remains in force after the delay grows to 48 hours.
	migrateDoctorTestUpdatePolicy(t, deps)
	probe := release.Target.tag
	srv := serveDoctorUpgradeTest(t, deps, filepath.Join(deps.scope.Path, "data"), &probe)
	result := automaticPolicyRun(nil, deps)
	if result.Result != "skipped" || result.EligibleAt == nil || !result.EligibleAt.After(*now) {
		t.Fatalf("policy run = %+v, want skipped while inside the delay", result)
	}
	assertDoctorUpgradeAdvice(t, srv, deps, probe, release.Target.tag, "run: sudo anvil upgrade")
	probe = ""
	*now = now.Add(6 * time.Minute) // Expire the successful release probe.
	cli := captureStdout(t, func() {
		writeDoctorLatestRelease(deps.current, probe, readDoctorUpdateObservation(), deps.now())
	})
	const probeWarning = "  ⚠ could not check GitHub for latest release\n"
	if !strings.HasPrefix(cli, probeWarning) {
		t.Errorf("CLI = %q, want original warning line %q", cli, probeWarning)
	}
	assertDoctorUpgradeAdvice(t, srv, deps, probe, release.Target.tag, "run: sudo anvil upgrade")
}

func TestDoctorUpgradeAdviceAfterInterruptedInstall(t *testing.T) {
	deps, release, now := automaticTestDeps(t)
	migrateDoctorTestUpdatePolicy(t, deps)
	probe := release.Target.tag
	srv := serveDoctorUpgradeTest(t, deps, filepath.Join(deps.scope.Path, "data"), &probe)
	*now = now.Add(22 * time.Hour)
	waiting := automaticPolicyRun(nil, deps)
	if waiting.Result != "waiting" || waiting.EligibleAt == nil || waiting.EligibleAt.Sub(*now) != time.Hour {
		t.Fatalf("policy run = %+v, want eligibility in one hour", waiting)
	}
	assertDoctorUpgradeAdvice(t, srv, deps, probe, probe, "installs automatically after "+formatAutoTime(*waiting.EligibleAt))
	before := adminRouteValue(t, srv, "test-token", "/admin/upgrade").(map[string]any)
	*now = *waiting.EligibleAt

	interrupted := errors.New("installer stopped after writing the marker")
	deps.upgrade = func(_ releaseTarget, _ bool, beforeApply func() error, _ func(func() error) error, _ func(string)) (upgradeApplyResult, error) {
		if err := beforeApply(); err != nil {
			return upgradeApplyResult{}, err
		}
		panic(interrupted)
	}
	func() {
		defer func() {
			if got := recover(); got != interrupted {
				t.Fatalf("interruption = %v, want %v", got, interrupted)
			}
		}()
		automaticPolicyRun(nil, deps)
	}()
	state, err := readAutoUpdateState(deps.paths.statePath, deps.scope)
	if err != nil || state.Installing == nil || state.Installing.Release != probe {
		t.Fatalf("install marker = %+v, err = %v", state.Installing, err)
	}

	const manual = "run: sudo anvil upgrade"
	for _, marker := range []string{"present", "unreadable"} {
		t.Run(marker, func(t *testing.T) {
			if marker == "unreadable" {
				if err := os.WriteFile(deps.paths.statePath, []byte("{"), 0644); err != nil {
					t.Fatal(err)
				}
			}
			assertDoctorUpgradeAdvice(t, srv, deps, probe, probe, manual)
			after := adminRouteValue(t, srv, "test-token", "/admin/upgrade").(map[string]any)
			if after["advice"] != manual {
				t.Errorf("GET /admin/upgrade advice = %q, want %q", after["advice"], manual)
			}
			delete(after, "advice")
			if !reflect.DeepEqual(before, after) {
				t.Errorf("GET /admin/upgrade changed existing status: before %v, after %v", before, after)
			}
		})
	}
}

func TestDoctorUpgradeAdviceAfterTimerStops(t *testing.T) {
	deps, release, _ := automaticTestDeps(t)
	migrateDoctorTestUpdatePolicy(t, deps)
	probe := release.Target.tag
	srv := serveDoctorUpgradeTest(t, deps, filepath.Join(deps.scope.Path, "data"), &probe)
	waiting := automaticPolicyRun(nil, deps)
	if waiting.Result != "waiting" || waiting.EligibleAt == nil {
		t.Fatalf("policy run = %+v, want waiting", waiting)
	}
	assertDoctorUpgradeAdvice(t, srv, deps, probe, probe, "installs automatically after "+formatAutoTime(*waiting.EligibleAt))
	for _, tc := range []struct {
		name, output string
		err          error
	}{
		{name: "stopped", output: "inactive"},
		{name: "unreadable", err: errors.New("systemd unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps.timerState = func(context.Context) (string, error) {
				return tc.output, tc.err
			}
			autoUpdateDepsProvider = func() autoUpdateDeps { return deps }
			assertDoctorUpgradeAdvice(t, srv, deps, probe, probe, "run: sudo anvil upgrade")
		})
	}
}

func migrateDoctorTestUpdatePolicy(t *testing.T, deps autoUpdateDeps) {
	t.Helper()
	previous := autoUpdateDepsProvider
	deps.systemctl = enabledTimerSystemctl
	deps.timerState = func(context.Context) (string, error) { return "active", nil }
	autoUpdateDepsProvider = func() autoUpdateDeps { return deps }
	t.Cleanup(func() { autoUpdateDepsProvider = previous })
	writeLegacyAutomaticUnits(t, deps, 48*time.Hour)
	if err := migrateAutomaticUpdates(deps, nil); err != nil {
		t.Fatal(err)
	}
}

func serveDoctorUpgradeTest(t *testing.T, deps autoUpdateDeps, dataDir string, probeTag *string) *api.Server {
	t.Helper()
	runtime := &nodeRuntime{cfg: &config.Config{Node: config.NodeConfig{DataDir: dataDir}}}
	admin := runtime.adminConfig()
	admin.Doctor = doctor.Inputs{
		Configured: true,
		Now:        deps.now,
		Version:    deps.current,
		LatestRelease: func(context.Context) (string, error) {
			if *probeTag == "" {
				return "", errors.New("release probe unavailable")
			}
			return *probeTag, nil
		},
		UpgradeObservation: admin.Doctor.UpgradeObservation,
		UpgradePolicyMatch: admin.Doctor.UpgradePolicyMatch,
	}
	admin.DoctorRefresh = nil
	srv := api.NewServer(api.ServerConfig{AuthToken: "test-token", Admin: admin})
	t.Cleanup(srv.Close)
	return srv
}

func assertDoctorUpgradeAdvice(t *testing.T, srv *api.Server, deps autoUpdateDeps, probe, latest, advice string) {
	t.Helper()
	cli := captureStdout(t, func() {
		writeDoctorLatestRelease(deps.current, probe, readDoctorUpdateObservation(), deps.now())
	})
	marker, status, summary := "✓", "ok", advice
	if advice == "run: sudo anvil upgrade" {
		marker, status = "⚠", "warn"
		summary = "check needs attention" // Golden warning summary from 78c21eb6.
	}
	if want := marker + " update available: " + latest + " → " + advice; !strings.Contains(cli, want) {
		t.Errorf("CLI = %q, want %q", cli, want)
	}
	report := adminRouteValue(t, srv, "test-token", "/admin/doctor").(map[string]any)
	assertDoctorUpgradeRow(t, report, advice, status, summary)
}

func assertDoctorUpgradeRow(t *testing.T, report map[string]any, advice, status, summary string) {
	t.Helper()
	for _, raw := range report["results"].([]any) {
		row := raw.(map[string]any)
		if row["id"] == "version.latest_release" {
			if row["summary"] != summary || row["status"] != status {
				t.Errorf("API row = %v, want %s and %q", row, status, summary)
			}
			fields, ok := row["fields"].(map[string]any)
			if !ok {
				t.Fatalf("API row has no fields: %v", row)
			}
			if status == "warn" && fields["advice"] != advice {
				t.Errorf("API advice = %q, want %q", fields["advice"], advice)
			}
			if fields["automatic"] != (status == "ok") {
				t.Errorf("API automatic = %v, want %t", fields["automatic"], status == "ok")
			}
			return
		}
	}
	t.Fatal("API response is missing version.latest_release")
}
