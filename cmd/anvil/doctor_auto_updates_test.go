package main

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

func TestDoctorAutomaticUpdateChecksPass(t *testing.T) {
	deps := healthyDoctorAutoDeps(t)
	checks := doctorAutomaticUpdateChecks(deps, false)
	if len(checks) != 6 {
		t.Fatalf("checks=%v", checks)
	}
	for _, check := range checks {
		if !check.Healthy {
			t.Errorf("%s failed: %s", check.Name, check.Message)
		}
	}
}

func TestDoctorAutomaticUpdateObservationSinceBoot(t *testing.T) {
	const observation = "automatic-update observation"
	const generation = "automatic-update generation"
	notice := []doctorAutoCheck{{
		Name:    observation,
		Notice:  true,
		Message: "no root observation since boot; the next anvil_upgrade.timer run writes it, or run 'sudo systemctl start anvil_upgrade.service'",
	}}
	failures := []doctorAutoCheck{
		{Name: observation, Message: "root observation is missing, invalid, or stale"},
		{Name: generation, Message: "root observation has not caught up within two hours"},
	}
	healthy := []doctorAutoCheck{{Name: observation, Healthy: true}, {Name: generation, Healthy: true}}
	tests := []struct {
		name           string
		missing        bool
		invalid        bool
		timerOutput    string
		triggerReadErr error
		want           []doctorAutoCheck
		wantIssues     int
	}{
		{name: "missing before first trigger", missing: true, timerOutput: "ActiveState=active\nLastTriggerUSecMonotonic=0\n", want: notice},
		{name: "missing with empty last trigger", missing: true, timerOutput: "ActiveState=active\nLastTriggerUSecMonotonic=", want: notice},
		{name: "missing with unavailable last trigger", missing: true, timerOutput: "ActiveState=active\nLastTriggerUSecMonotonic= n/a\n", want: notice},
		{name: "missing after a trigger", missing: true, timerOutput: "ActiveState=active\nLastTriggerUSecMonotonic=52min 23.370763s", want: failures, wantIssues: 2},
		{name: "missing with systemctl error", missing: true, timerOutput: "ActiveState=active\nLastTriggerUSecMonotonic=0", triggerReadErr: errors.New("systemctl failed"), want: failures, wantIssues: 2},
		{name: "fresh observation", timerOutput: "ActiveState=active\nLastTriggerUSecMonotonic=0", want: healthy},
		{name: "invalid observation", invalid: true, timerOutput: "ActiveState=active\nLastTriggerUSecMonotonic=0", want: failures, wantIssues: 2},
		{name: "missing with inactive timer", missing: true, timerOutput: "ActiveState=inactive\nLastTriggerUSecMonotonic=0", want: failures, wantIssues: 2},
		{name: "missing with failed timer", missing: true, timerOutput: "ActiveState=failed\nLastTriggerUSecMonotonic=0", want: failures, wantIssues: 2},
		{name: "missing with no active state", missing: true, timerOutput: "LastTriggerUSecMonotonic=0", want: failures, wantIssues: 2},
		{name: "missing before first trigger with reversed properties", missing: true, timerOutput: "LastTriggerUSecMonotonic=0\nActiveState=active", want: notice},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			deps := healthyDoctorAutoDeps(t)
			if test.missing {
				if err := os.Remove(deps.paths.observedPath); err != nil {
					t.Fatal(err)
				}
			}
			if test.invalid {
				if err := os.WriteFile(deps.paths.observedPath, []byte(`{"bad":true}`), 0644); err != nil {
					t.Fatal(err)
				}
			}
			systemctl := deps.systemctl
			triggerRead := false
			deps.systemctl = func(args ...string) (string, error) {
				if slices.Equal(args, []string{"show", "-p", "ActiveState", "-p", "LastTriggerUSecMonotonic", autoTimerName}) {
					triggerRead = true
					return test.timerOutput, test.triggerReadErr
				}
				return systemctl(args...)
			}
			var got []doctorAutoCheck
			for _, check := range doctorAutomaticUpdateChecks(deps, false) {
				if check.Name == observation || check.Name == generation {
					got = append(got, check)
				}
			}
			if !slices.Equal(got, test.want) {
				t.Errorf("checks = %+v, want %+v", got, test.want)
			}
			if triggerRead != test.missing {
				t.Errorf("last trigger queried = %t, want %t", triggerRead, test.missing)
			}
			if issues := printDoctorAutomaticUpdateChecks(deps, false); issues != test.wantIssues {
				t.Errorf("counted issues = %d, want %d", issues, test.wantIssues)
			}
		})
	}
}

func TestAutomaticUpdateJudgmentSkipsNonNodeUnits(t *testing.T) {
	deps := healthyDoctorAutoDeps(t)
	writeUnit := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(deps.paths.systemdDir, name+".service"), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	const helper, unknown = "anvil-maintenance", "anvil-unknown"
	writeUnit(helper, "[Service]\nType=oneshot\nUser=root\nExecStart=/usr/bin/true\n")
	for _, check := range doctorAutomaticUpdateChecks(deps, false) {
		if !check.Healthy {
			t.Errorf("with non-node unit, %s failed: %s", check.Name, check.Message)
		}
	}

	writeUnit(unknown, "[Service]\nType=oneshot\nExecStart=/bin/sh -c true\n")
	candidates, reasons := readAutomaticPolicies(deps)
	if len(reasons) != 2 || reasons[unknown] != updatepolicy.ReasonUnitUnrecognized || reasons["anvil-a"] != updatepolicy.ReasonValid {
		t.Errorf("unexpected per-service reasons: %v", reasons)
	}
	if len(candidates) != 1 || candidates[0].Target.Service != "anvil-a" || !candidates[0].Desired.Enabled || candidates[0].Desired.DelaySeconds != 86400 || candidates[0].Desired.Generation != 4 {
		t.Errorf("node policy was not read as configured: %+v", candidates)
	}
	for _, check := range doctorAutomaticUpdateChecks(deps, false) {
		if check.Name == "automatic-update desired state" {
			if check.Healthy || !strings.Contains(check.Message, unknown+" (unit_unrecognized") || strings.Contains(check.Message, helper) {
				t.Errorf("unexpected desired-state check: %+v", check)
			}
			return
		}
	}
	t.Fatal("doctor omitted the automatic-update desired state check")
}

func TestAutomaticUpdateJudgesNodeWithPendingNonNodeDropIn(t *testing.T) {
	deps := healthyDoctorAutoDeps(t)
	const service = "anvil-a"
	const unit = service + ".service"
	query := deps.unitInfo
	loaded, err := query(unit)
	if err != nil {
		t.Fatal(err)
	}
	dropInDir := filepath.Join(deps.paths.systemdDir, unit+".d")
	if err := os.Mkdir(dropInDir, 0755); err != nil {
		t.Fatal(err)
	}
	const oneshot = "[Service]\nType=oneshot\nUser=root\nExecStart=\nExecStart=/usr/bin/true\n"
	if err := os.WriteFile(filepath.Join(dropInDir, "pending.conf"), []byte(oneshot), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deps.paths.systemdDir, "anvil-maintenance.service"), []byte(oneshot), 0644); err != nil {
		t.Fatal(err)
	}
	loaded.NeedDaemonReload = "yes"
	deps.unitInfo = func(name string) (effectiveUnit, error) {
		if name == unit {
			return loaded, nil
		}
		return query(name)
	}
	judgments, err := judgeNodeUnits(deps)
	if err != nil || len(judgments) != 1 || judgments[0].Service != service || judgments[0].Reason != updatepolicy.UnitReasonNeedDaemonReload {
		t.Fatalf("want only %s judged with the daemon-reload reason, got %+v (err %v)", service, judgments, err)
	}
	targets, reasons, err := scanRootAutoServiceTargets(deps)
	if err != nil || len(targets) != 0 || len(reasons) != 1 || reasons[service] != updatepolicy.ReasonUnitUnrecognized {
		t.Fatalf("want only %s reported as unit_unrecognized, got targets=%+v reasons=%v err=%v", service, targets, reasons, err)
	}
}

func TestDoctorRefusesFlaglessAutomaticService(t *testing.T) {
	deps := healthyDoctorAutoDeps(t)
	path := filepath.Join(deps.paths.systemdDir, autoServiceName)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	raw = []byte(strings.ReplaceAll(string(raw), " --policy=desired", ""))
	if err := os.WriteFile(path, raw, 0644); err != nil {
		t.Fatal(err)
	}
	for _, check := range doctorAutomaticUpdateChecks(deps, false) {
		if check.Name == "automatic-update units" && check.Healthy {
			t.Fatalf("flagless service accepted: %+v", check)
		}
	}
}

func TestAutomaticServiceDropInIsReportedAndRefused(t *testing.T) {
	deps := healthyDoctorAutoDeps(t)
	dropInDir := filepath.Join(deps.paths.systemdDir, autoServiceName+".d")
	if err := os.Mkdir(dropInDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dropInDir, "override.conf"), []byte("[Service]\nExecStart=\nExecStart=/usr/local/bin/anvil upgrade auto run\n"), 0644); err != nil {
		t.Fatal(err)
	}
	for _, check := range doctorAutomaticUpdateChecks(deps, false) {
		if check.Name == "automatic-update units" {
			if check.Healthy || !strings.Contains(check.Message, autoServiceName+".d") {
				t.Fatalf("drop-in check=%+v", check)
			}
		}
	}
	if _, err := enableAutomaticUpdates(defaultAutoUpdateDelay, deps); err == nil {
		t.Fatal("auto on accepted an automatic-update service drop-in")
	}
	if _, err := disableAutomaticUpdates(deps); err == nil {
		t.Fatal("auto off accepted an automatic-update service drop-in")
	}
	if err := migrateAutomaticUpdates(deps, nil); err == nil {
		t.Fatal("migration accepted an automatic-update service drop-in")
	}
}

func TestDoctorAutomaticUpdateChecksFailIndividually(t *testing.T) {
	tests := []struct {
		name   string
		check  string
		mutate func(*testing.T, *autoUpdateDeps)
	}{
		{"timer missing", "automatic-update units", func(t *testing.T, deps *autoUpdateDeps) {
			if err := os.Remove(filepath.Join(deps.paths.systemdDir, autoTimerName)); err != nil {
				t.Fatal(err)
			}
		}},
		{"desired invalid", "automatic-update desired state", func(t *testing.T, deps *autoUpdateDeps) {
			targets, _, _ := scanRootAutoServiceTargets(*deps)
			if err := os.WriteFile(filepath.Join(targets[0].DataDir, updatepolicy.DesiredFileName), []byte(`{"bad":true}`), 0600); err != nil {
				t.Fatal(err)
			}
		}},
		{"observation stale", "automatic-update observation", func(t *testing.T, deps *autoUpdateDeps) {
			observed, _, _ := deps.scope.ReadObserved(deps.paths.observedPath)
			observed.CheckedAt = deps.now().Add(-2*time.Hour - time.Second).Unix()
			if err := deps.scope.WriteObserved(deps.paths.observedPath, observed); err != nil {
				t.Fatal(err)
			}
		}},
		{"key missing", "automatic-update trusted key", func(_ *testing.T, deps *autoUpdateDeps) {
			deps.hasKeys = func() error { return errors.New("missing") }
		}},
		{"generation stale", "automatic-update generation", func(t *testing.T, deps *autoUpdateDeps) {
			targets, _, _ := scanRootAutoServiceTargets(*deps)
			writeTargetDesired(t, targets[0], updatepolicy.Desired{Enabled: true, DelaySeconds: 86400, Generation: 8, UpdatedAt: deps.now().Add(-3 * time.Hour).Unix()})
		}},
		{"nodes disagree", "automatic-update node agreement", func(t *testing.T, deps *autoUpdateDeps) {
			dataB := filepath.Join(filepath.Dir(deps.paths.systemdDir), "data-b")
			addAutoTestUnit(t, deps.paths.systemdDir, "anvil-b", dataB)
			targets, _, _ := scanRootAutoServiceTargets(*deps)
			writeTargetDesired(t, targets[1], updatepolicy.Desired{Enabled: false, DelaySeconds: 5, Generation: 2, UpdatedAt: deps.now().Unix()})
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			deps := healthyDoctorAutoDeps(t)
			test.mutate(t, &deps)
			checks := doctorAutomaticUpdateChecks(deps, false)
			found := false
			for _, check := range checks {
				if check.Name == test.check {
					found = true
					if check.Healthy {
						t.Fatalf("check unexpectedly healthy: %+v", check)
					}
				}
			}
			if !found {
				t.Fatalf("missing check %q: %v", test.check, checks)
			}
		})
	}
}

func TestDoctorNamesNodeWithMissingDesiredState(t *testing.T) {
	deps := healthyDoctorAutoDeps(t)
	dataB := filepath.Join(deps.scope.Path, "data-b")
	addAutoTestUnit(t, deps.paths.systemdDir, "anvil-b", dataB)
	for _, check := range doctorAutomaticUpdateChecks(deps, false) {
		if check.Name == "automatic-update desired state" && !strings.Contains(check.Message, "anvil-b (desired_missing)") {
			t.Fatalf("check=%+v", check)
		}
	}
}

func healthyDoctorAutoDeps(t *testing.T) autoUpdateDeps {
	t.Helper()
	deps, _, now := automaticTestDeps(t)
	deps.systemctl = enabledTimerSystemctl
	targets, _, _ := scanRootAutoServiceTargets(deps)
	desired := updatepolicy.Desired{Enabled: true, DelaySeconds: 86400, Generation: 4, UpdatedAt: now.Unix()}
	writeTargetDesired(t, targets[0], desired)
	if err := installAutomaticUpdateUnits(deps); err != nil {
		t.Fatal(err)
	}
	observed := updatepolicy.Observed{
		CheckedAt: now.Unix(), Effective: updatepolicy.Effective{Enabled: true, DelaySeconds: 86400, Generation: 4, SourceService: "anvil-a"},
		PerService: map[string]string{"anvil-a": updatepolicy.ReasonValid}, Outcome: "up_to_date", RunningVersion: deps.current, LatestVersion: deps.current,
	}
	if err := deps.scope.WriteObserved(deps.paths.observedPath, observed); err != nil {
		t.Fatal(err)
	}
	return deps
}
