package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

func TestReviewUnitRecognitionChecksNodeIdentityProperties(t *testing.T) {
	tests := []struct {
		name, body, reason string
	}{
		{"dynamic user", "[Service]\nDynamicUser=yes\n", "DynamicUser"},
		{"supplementary groups", "[Service]\nSupplementaryGroups=wheel\n", "SupplementaryGroups"},
		{"unrelied-on environment", "[Service]\nEnvironment=MODE=other\n", ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			deps, _, _ := automaticTestDeps(t)
			deps = rootedSystemdDeps(t, deps)
			writeDropIn(t, deps.scope.Path, "etc/systemd/system/anvil-a.service.d", "identity.conf", test.body)
			judgments, err := judgeNodeUnits(deps)
			if err != nil || len(judgments) != 1 || judgments[0].Reason != test.reason {
				t.Fatalf("judgments=%+v err=%v want reason %q", judgments, err, test.reason)
			}
		})
	}
}

func TestReviewUnitRecognitionRejectsMissingRequestedProperty(t *testing.T) {
	t.Run("missing single value", func(t *testing.T) {
		deps, _, _ := automaticTestDeps(t)
		fake := newFakeSystemd(deps.paths.systemdDir)
		deps.unitInfo = func(unit string) (effectiveUnit, error) {
			return queryEffectiveUnit(unit, func(ctx context.Context, args ...string) ([]byte, error) {
				raw, err := fake.show(ctx, args...)
				lines := strings.Split(string(raw), "\n")
				kept := lines[:0]
				for _, line := range lines {
					if !strings.HasPrefix(line, "User=") {
						kept = append(kept, line)
					}
				}
				return []byte(strings.Join(kept, "\n")), err
			})
		}
		judgments, err := judgeNodeUnits(deps)
		if err != nil || len(judgments) != 1 || judgments[0].Reason != "User" {
			t.Fatalf("judgments=%+v err=%v", judgments, err)
		}
	})
	t.Run("missing repeatable list", func(t *testing.T) {
		deps, _, _ := automaticTestDeps(t)
		fake := newFakeSystemd(deps.paths.systemdDir)
		deps.unitInfo = func(unit string) (effectiveUnit, error) {
			return queryEffectiveUnit(unit, func(ctx context.Context, args ...string) ([]byte, error) {
				raw, err := fake.show(ctx, args...)
				lines := strings.Split(string(raw), "\n")
				kept := lines[:0]
				for _, line := range lines {
					if !strings.HasPrefix(line, "ExecStartPost=") {
						kept = append(kept, line)
					}
				}
				return []byte(strings.Join(kept, "\n")), err
			})
		}
		judgments, err := judgeNodeUnits(deps)
		if err != nil || len(judgments) != 1 || judgments[0].Reason != "" {
			t.Fatalf("judgments=%+v err=%v", judgments, err)
		}
	})
	t.Run("complete empty lists", func(t *testing.T) {
		properties := []string{"ExecStart", "ExecStartEx", "TimersMonotonic"}
		info, err := parseEffectiveUnit([]byte("ExecStart=\nExecStartEx=\nTimersMonotonic=\n"), properties)
		if err != nil || len(info.ExecStart) != 0 || len(info.ExecStartEx) != 0 || len(info.TimersMonotonic) != 0 {
			t.Fatalf("info=%+v err=%v", info, err)
		}
	})
}

func TestReviewDropInAddedDuringRootCheckIsNotRecordedAsRecognized(t *testing.T) {
	t.Run("reported paths differ from snapshot", func(t *testing.T) {
		deps, _, _ := automaticTestDeps(t)
		deps = rootedSystemdDeps(t, deps)
		fake := newFakeSystemd(deps.paths.systemdDir)
		calls := 0
		deps.unitInfo = func(unit string) (effectiveUnit, error) {
			info, err := fake.unitInfo(unit)
			calls++
			if calls == 1 {
				writeDropIn(t, deps.scope.Path, "etc/systemd/system/anvil-a.service.d", "late.conf", "[Service]\nUser=nobody\n")
			}
			return info, err
		}
		judgments, err := judgeNodeUnits(deps)
		if err != nil || len(judgments) != 1 || judgments[0].Reason != "DropInPaths" {
			t.Fatalf("judgments=%+v err=%v", judgments, err)
		}
	})
	t.Run("reload becomes pending after snapshot", func(t *testing.T) {
		deps, _, _ := automaticTestDeps(t)
		fake := newFakeSystemd(deps.paths.systemdDir)
		calls := 0
		deps.unitInfo = func(unit string) (effectiveUnit, error) {
			calls++
			if calls == 2 {
				fake.needReload[unit] = true
			}
			return fake.unitInfo(unit)
		}
		judgments, err := judgeNodeUnits(deps)
		if err != nil || len(judgments) != 1 || judgments[0].Reason != "NeedDaemonReload" {
			t.Fatalf("judgments=%+v err=%v", judgments, err)
		}
	})
	t.Run("complete second result changes user", func(t *testing.T) {
		deps, _, _ := automaticTestDeps(t)
		fake := newFakeSystemd(deps.paths.systemdDir)
		calls := 0
		deps.unitInfo = func(unit string) (effectiveUnit, error) {
			calls++
			if calls == 2 {
				fake.running[unit] = map[string]string{"User": "root"}
			}
			return fake.unitInfo(unit)
		}
		judgments, err := judgeNodeUnits(deps)
		if err != nil || len(judgments) != 1 || judgments[0].Reason != "User" {
			t.Fatalf("judgments=%+v err=%v", judgments, err)
		}
	})
	t.Run("drop-in snapshot repeats after second result", func(t *testing.T) {
		deps, _, _ := automaticTestDeps(t)
		deps = rootedSystemdDeps(t, deps)
		fake := newFakeSystemd(deps.paths.systemdDir)
		calls := 0
		deps.unitInfo = func(unit string) (effectiveUnit, error) {
			info, err := fake.unitInfo(unit)
			calls++
			if calls == 2 {
				writeDropIn(t, deps.scope.Path, "etc/systemd/system/anvil-a.service.d", "after-show.conf", "[Service]\nUser=root\n")
			}
			return info, err
		}
		judgments, err := judgeNodeUnits(deps)
		if err != nil || len(judgments) != 1 || judgments[0].Reason != nodeReasonFiles {
			t.Fatalf("judgments=%+v err=%v", judgments, err)
		}
	})
}

func TestReviewInvalidSiblingDoesNotCreateRollbackEvidence(t *testing.T) {
	deps, _, now := automaticTestDeps(t)
	dataB := filepath.Join(deps.scope.Path, "data-b")
	addAutoTestUnit(t, deps.paths.systemdDir, "anvil-b", dataB)
	targets, _, err := scanRootAutoServiceTargets(deps)
	if err != nil || len(targets) != 2 {
		t.Fatalf("targets=%+v err=%v", targets, err)
	}
	wantA := updatepolicy.Desired{Enabled: true, DelaySeconds: 123, Generation: 7, UpdatedAt: now.Add(-time.Minute).Unix()}
	writeTargetDesired(t, targets[0], wantA)
	invalidPath := filepath.Join(dataB, updatepolicy.DesiredFileName)
	const invalid = `{"invalid":"SENTINEL"}`
	if err := os.WriteFile(invalidPath, []byte(invalid), 0600); err != nil {
		t.Fatal(err)
	}
	report, err := migrateAutomaticUpdatesReport(deps, nil)
	if err != nil || report.RecordedOff {
		t.Fatalf("report=%+v err=%v", report, err)
	}
	desiredA, reason, err := deps.scope.ReadDesired(targets[0].DataDir, targets[0].UID, deps.now())
	if err != nil || reason != updatepolicy.ReasonValid || desiredA != wantA {
		t.Fatalf("anvil-a desired=%+v reason=%s err=%v", desiredA, reason, err)
	}
	if raw, err := os.ReadFile(invalidPath); err != nil || string(raw) != invalid {
		t.Fatalf("anvil-b policy=%q err=%v", raw, err)
	}
}

func TestReviewSchedulerNeedingDaemonReloadIsRefused(t *testing.T) {
	actions := []struct {
		name string
		run  func(autoUpdateDeps) error
	}{
		{"auto on", func(deps autoUpdateDeps) error {
			_, err := enableAutomaticUpdates(defaultAutoUpdateDelay, deps)
			return err
		}},
		{"auto off", func(deps autoUpdateDeps) error {
			_, err := disableAutomaticUpdates(deps)
			return err
		}},
		{"migration", func(deps autoUpdateDeps) error { return migrateAutomaticUpdates(deps, nil) }},
	}
	for _, action := range actions {
		t.Run(action.name, func(t *testing.T) {
			deps := healthyDoctorAutoDeps(t)
			servicePath := filepath.Join(deps.paths.systemdDir, autoServiceName)
			before, err := updatepolicy.StatUnitFile(servicePath)
			if err != nil {
				t.Fatal(err)
			}
			fake := newFakeSystemd(deps.paths.systemdDir)
			fake.needReload[autoServiceName] = true
			deps.unitInfo = fake.unitInfo
			deps.systemctl = func(args ...string) (string, error) {
				if len(args) != 0 && args[0] == "daemon-reload" {
					delete(fake.needReload, autoServiceName)
				}
				return enabledTimerSystemctl(args...)
			}
			if err := action.run(deps); err == nil {
				t.Fatalf("%s accepted a scheduler pending daemon-reload", action.name)
			}
			after, err := updatepolicy.StatUnitFile(servicePath)
			if err != nil || after != before {
				t.Fatalf("scheduler rewritten: before=%+v after=%+v err=%v", before, after, err)
			}
		})
	}
	deps := healthyDoctorAutoDeps(t)
	fake := newFakeSystemd(deps.paths.systemdDir)
	fake.needReload[autoServiceName] = true
	deps.unitInfo = fake.unitInfo
	want := autoServiceName + ": the unit changed on disk since systemd loaded it; run 'sudo systemctl daemon-reload'"
	if check := unitsCheck(t, deps); check.Healthy || check.Message != want {
		t.Fatalf("doctor check=%+v want %q", check, want)
	}
}
