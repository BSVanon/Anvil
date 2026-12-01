package main

import (
	"errors"
	"os"
	"path/filepath"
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
