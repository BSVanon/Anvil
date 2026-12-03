package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

func TestAutomaticUpdateMigration(t *testing.T) {
	t.Run("enabled timer keeps 48 hour delay", func(t *testing.T) {
		deps, _, _ := automaticTestDeps(t)
		writeLegacyAutomaticUnits(t, deps, 48*time.Hour)
		deps.systemctl = enabledTimerSystemctl
		if err := migrateAutomaticUpdates(deps, nil); err != nil {
			t.Fatal(err)
		}
		desired := onlyDesiredPolicy(t, deps)
		if !desired.Enabled || desired.DelaySeconds != 172800 {
			t.Fatalf("desired=%+v", desired)
		}
	})
	t.Run("no timer migrates disabled", func(t *testing.T) {
		deps, _, _ := automaticTestDeps(t)
		if err := migrateAutomaticUpdates(deps, nil); err != nil {
			t.Fatal(err)
		}
		desired := onlyDesiredPolicy(t, deps)
		if desired.Enabled || desired.DelaySeconds != 86400 {
			t.Fatalf("desired=%+v", desired)
		}
	})
	t.Run("rerun changes nothing", func(t *testing.T) {
		deps, _, now := automaticTestDeps(t)
		writeLegacyAutomaticUnits(t, deps, 48*time.Hour)
		deps.systemctl = enabledTimerSystemctl
		if err := migrateAutomaticUpdates(deps, nil); err != nil {
			t.Fatal(err)
		}
		before := onlyDesiredPolicy(t, deps)
		*now = now.Add(time.Hour)
		if err := migrateAutomaticUpdates(deps, nil); err != nil {
			t.Fatal(err)
		}
		if after := onlyDesiredPolicy(t, deps); after != before {
			t.Fatalf("before=%+v after=%+v", before, after)
		}
	})
	t.Run("new marked unit keeps existing policy authoritative", func(t *testing.T) {
		deps, _, now := automaticTestDeps(t)
		targets, _, _ := scanRootAutoServiceTargets(deps)
		operator := updatepolicy.Desired{Enabled: false, DelaySeconds: 17, Generation: 91, UpdatedAt: now.Unix()}
		writeTargetDesired(t, targets[0], operator)
		if err := os.WriteFile(filepath.Join(deps.paths.systemdDir, autoServiceName), []byte(renderAutoService()), 0644); err != nil {
			t.Fatal(err)
		}
		deps.systemctl = enabledTimerSystemctl
		if err := migrateAutomaticUpdates(deps, nil); err != nil {
			t.Fatal(err)
		}
		if got := onlyDesiredPolicy(t, deps); got != operator {
			t.Fatalf("desired=%+v want=%+v", got, operator)
		}
	})
}

func TestV380SchedulerServiceNeedsNoRewriteDuringUpgradeOrDoctor(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	service := strings.Replace(renderAutoService(), "CapabilityBoundingSet=\n", "", 1)
	servicePath := filepath.Join(deps.paths.systemdDir, autoServiceName)
	if err := os.WriteFile(servicePath, []byte(service), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deps.paths.systemdDir, autoTimerName), []byte(renderAutoTimer()), 0644); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(servicePath)
	if err != nil {
		t.Fatal(err)
	}
	deps.systemctl = enabledTimerSystemctl
	if err := migrateAutomaticUpdates(deps, nil); err != nil {
		t.Fatalf("upgrade migration: %v", err)
	}
	for _, check := range doctorAutomaticUpdateRemediation(deps) {
		if !check.Healthy && !check.Notice {
			t.Fatalf("doctor remediation: %+v", check)
		}
	}
	after, err := os.Stat(servicePath)
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("scheduler service was rewritten: before=%v after=%v err=%v", before, after, err)
	}
}

func TestReupgradeUsesLegacyOnStateAfterRollback(t *testing.T) {
	deps, _, now := automaticTestDeps(t)
	targets, _, _ := scanRootAutoServiceTargets(deps)
	off := updatepolicy.Desired{Enabled: false, DelaySeconds: 86400, Generation: 4, UpdatedAt: now.Unix()}
	writeTargetDesired(t, targets[0], off)
	if err := installAutomaticUpdateUnits(deps); err != nil {
		t.Fatal(err)
	}
	writeLegacyAutomaticUnits(t, deps, 48*time.Hour)
	deps.systemctl = enabledTimerSystemctl
	*now = now.Add(time.Hour)
	if err := migrateAutomaticUpdates(deps, nil); err != nil {
		t.Fatal(err)
	}
	got := onlyDesiredPolicy(t, deps)
	if !got.Enabled || got.DelaySeconds != 172800 || got.Generation != 5 || got.UpdatedAt != now.Unix() {
		t.Fatalf("desired=%+v", got)
	}
}

func TestMigrationCopiesNewestValidPolicyToMissingSibling(t *testing.T) {
	deps, _, now := automaticTestDeps(t)
	dataB := filepath.Join(deps.scope.Path, "data-b")
	addAutoTestUnit(t, deps.paths.systemdDir, "anvil-b", dataB)
	targets, _, _ := scanRootAutoServiceTargets(deps)
	want := updatepolicy.Desired{Enabled: true, DelaySeconds: 123, Generation: 7, UpdatedAt: now.Add(-time.Minute).Unix()}
	writeTargetDesired(t, targets[0], want)
	if err := os.WriteFile(filepath.Join(deps.paths.systemdDir, autoServiceName), []byte(renderAutoService()), 0644); err != nil {
		t.Fatal(err)
	}
	if err := migrateAutomaticUpdates(deps, nil); err != nil {
		t.Fatal(err)
	}
	candidates, reasons := readAutomaticPolicies(deps)
	if len(candidates) != 2 || reasons["anvil-a"] != updatepolicy.ReasonValid || reasons["anvil-b"] != updatepolicy.ReasonValid {
		t.Fatalf("candidates=%+v reasons=%v", candidates, reasons)
	}
	for _, candidate := range candidates {
		if candidate.Desired != want {
			t.Fatalf("%s desired=%+v want=%+v", candidate.Target.Service, candidate.Desired, want)
		}
	}
}

func TestFreshPartialInstallKeepsValidPolicyAndWritesMissingNodeOff(t *testing.T) {
	deps, _, now := automaticTestDeps(t)
	dataB := filepath.Join(deps.scope.Path, "data-b")
	addAutoTestUnit(t, deps.paths.systemdDir, "anvil-b", dataB)
	targets, _, _ := scanRootAutoServiceTargets(deps)
	wantA := updatepolicy.Desired{Enabled: true, DelaySeconds: 123, Generation: 7, UpdatedAt: now.Add(-time.Minute).Unix()}
	writeTargetDesired(t, targets[0], wantA)
	if err := migrateAutomaticUpdates(deps, nil); err != nil {
		t.Fatal(err)
	}
	candidates, reasons := readAutomaticPolicies(deps)
	if len(candidates) != 2 || reasons["anvil-a"] != updatepolicy.ReasonValid || reasons["anvil-b"] != updatepolicy.ReasonValid {
		t.Fatalf("candidates=%+v reasons=%v", candidates, reasons)
	}
	for _, candidate := range candidates {
		switch candidate.Target.Service {
		case "anvil-a":
			if candidate.Desired != wantA {
				t.Fatalf("anvil-a desired=%+v want=%+v", candidate.Desired, wantA)
			}
		case "anvil-b":
			if candidate.Desired.Enabled || candidate.Desired.DelaySeconds != 86400 {
				t.Fatalf("anvil-b desired=%+v", candidate.Desired)
			}
		}
	}
}

func TestMigrationCurrentTimerWithoutServiceKeepsAPIOff(t *testing.T) {
	deps, _, now := automaticTestDeps(t)
	targets, _, err := scanRootAutoServiceTargets(deps)
	if err != nil || len(targets) != 1 {
		t.Fatalf("targets=%+v err=%v", targets, err)
	}
	want := updatepolicy.Desired{Enabled: false, DelaySeconds: 71, Generation: 9, UpdatedAt: now.Unix()}
	writeTargetDesired(t, targets[0], want)
	if err := os.WriteFile(filepath.Join(deps.paths.systemdDir, autoTimerName), []byte(renderAutoTimer()), 0644); err != nil {
		t.Fatal(err)
	}
	deps.systemctl = enabledTimerSystemctl
	if err := migrateAutomaticUpdates(deps, nil); err != nil {
		t.Fatal(err)
	}
	if got := onlyDesiredPolicy(t, deps); got != want {
		t.Fatalf("desired=%+v want=%+v", got, want)
	}
}

func TestReupgradeAfterOlderOffAndNewNodeUsesInstallMarkerToWriteAllOff(t *testing.T) {
	deps, _, now := automaticTestDeps(t)
	dataB := filepath.Join(deps.scope.Path, "data-b")
	addAutoTestUnit(t, deps.paths.systemdDir, "anvil-b", dataB)
	targets, _, err := scanRootAutoServiceTargets(deps)
	if err != nil || len(targets) != 2 {
		t.Fatalf("targets=%+v err=%v", targets, err)
	}
	for _, target := range targets {
		writeTargetDesired(t, target, updatepolicy.Desired{Enabled: true, DelaySeconds: 123, Generation: 7, UpdatedAt: now.Unix()})
	}
	if err := installAutomaticUpdateUnits(deps); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{autoServiceName, autoTimerName} {
		if err := os.Remove(filepath.Join(deps.paths.systemdDir, name)); err != nil {
			t.Fatal(err)
		}
	}
	dataC := filepath.Join(deps.scope.Path, "data-c")
	addAutoTestUnit(t, deps.paths.systemdDir, "anvil-c", dataC)
	*now = now.Add(time.Hour)
	report, err := migrateAutomaticUpdatesReport(deps, nil)
	if err != nil || !report.RecordedOff {
		t.Fatalf("report=%+v err=%v", report, err)
	}
	candidates, reasons := readAutomaticPolicies(deps)
	if len(candidates) != 3 {
		t.Fatalf("candidates=%+v reasons=%v", candidates, reasons)
	}
	for _, candidate := range candidates {
		if candidate.Desired.Enabled || candidate.Desired.UpdatedAt <= now.Add(-time.Hour).Unix() {
			t.Fatalf("%s desired=%+v", candidate.Target.Service, candidate.Desired)
		}
	}
}

func TestMigrationLeavesInvalidAndUnsafeDesiredFilesUnchanged(t *testing.T) {
	for _, mode := range []os.FileMode{0600, 0666} {
		t.Run(mode.String(), func(t *testing.T) {
			deps, _, _ := automaticTestDeps(t)
			targets, _, _ := scanRootAutoServiceTargets(deps)
			path := filepath.Join(targets[0].DataDir, updatepolicy.DesiredFileName)
			const raw = `{"invalid":"SENTINEL"}`
			if err := os.WriteFile(path, []byte(raw), mode); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, mode); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(deps.paths.systemdDir, autoServiceName), []byte(renderAutoService()), 0644); err != nil {
				t.Fatal(err)
			}
			if err := migrateAutomaticUpdates(deps, nil); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(path)
			if err != nil || string(got) != raw {
				t.Fatalf("content=%q err=%v", got, err)
			}
			info, err := os.Stat(path)
			if err != nil || info.Mode().Perm() != mode {
				t.Fatalf("mode=%v err=%v", info.Mode().Perm(), err)
			}
		})
	}
}

func TestMigrationWritesObservationThatPassesFirstDoctorCheck(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	writeLegacyAutomaticUnits(t, deps, 48*time.Hour)
	deps.systemctl = enabledTimerSystemctl
	if err := migrateAutomaticUpdates(deps, nil); err != nil {
		t.Fatal(err)
	}
	for _, check := range doctorAutomaticUpdateChecks(deps, false) {
		if !check.Healthy {
			t.Fatalf("%s: %s", check.Name, check.Message)
		}
	}
}

func TestLegacyRunDelayMigratesThenRuns(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	delay := 48 * time.Hour
	result := automaticPolicyRun(&delay, deps)
	desired := onlyDesiredPolicy(t, deps)
	observed, reason, err := deps.scope.ReadObserved(deps.paths.observedPath)
	if result.Result != "waiting" || !desired.Enabled || desired.DelaySeconds != 172800 || err != nil || reason != "" || observed.Outcome != "waiting_delay" {
		t.Fatalf("result=%+v desired=%+v observed=%+v reason=%s err=%v", result, desired, observed, reason, err)
	}
}

func writeLegacyAutomaticUnits(t *testing.T, deps autoUpdateDeps, delay time.Duration) {
	t.Helper()
	service := strings.Replace(renderAutoService(), "upgrade auto run --policy=desired", "upgrade auto run --delay "+formatAutoDelay(delay), 1)
	if err := os.WriteFile(filepath.Join(deps.paths.systemdDir, autoServiceName), []byte(service), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deps.paths.systemdDir, autoTimerName), []byte(renderAutoTimer()), 0644); err != nil {
		t.Fatal(err)
	}
}

func enabledTimerSystemctl(args ...string) (string, error) {
	if len(args) > 0 && args[0] == "is-enabled" {
		return "enabled", nil
	}
	return "", nil
}

func onlyDesiredPolicy(t *testing.T, deps autoUpdateDeps) updatepolicy.Desired {
	t.Helper()
	candidates, reasons := readAutomaticPolicies(deps)
	if len(candidates) != 1 {
		t.Fatalf("candidates=%+v reasons=%v", candidates, reasons)
	}
	return candidates[0].Desired
}

// The notice for a node with no desired state names the policy written for
// it: a v3.8.0 box whose timer was on keeps on, so it must not say off.
func TestMigrationNoticeNamesThePolicyWritten(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	writeLegacyAutomaticUnits(t, deps, 48*time.Hour)
	deps.systemctl = enabledTimerSystemctl
	report, err := migrateAutomaticUpdatesReport(deps, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := missingDesiredMessage(report.Missing, report.MissingPolicy), "nodes with no desired state were written as on with a 48h release delay: anvil-a"; got != want {
		t.Fatalf("message=%q want %q", got, want)
	}

	deps, _, _ = automaticTestDeps(t)
	report, err = migrateAutomaticUpdatesReport(deps, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := missingDesiredMessage(report.Missing, report.MissingPolicy), "nodes with no desired state were written as off: anvil-a"; got != want {
		t.Fatalf("message=%q want %q", got, want)
	}
}
