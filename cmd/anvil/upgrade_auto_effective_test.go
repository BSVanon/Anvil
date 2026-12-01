package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

func unitsCheck(t *testing.T, deps autoUpdateDeps) doctorAutoCheck {
	t.Helper()
	for _, check := range doctorAutomaticUpdateChecks(deps, false) {
		if check.Name == "automatic-update units" {
			return check
		}
	}
	t.Fatal("no automatic-update units check")
	return doctorAutoCheck{}
}

func assertSchedulerChangesRefused(t *testing.T, deps autoUpdateDeps) {
	t.Helper()
	if _, err := enableAutomaticUpdates(defaultAutoUpdateDelay, deps); err == nil {
		t.Fatal("auto on reported success")
	}
	if _, err := disableAutomaticUpdates(deps); err == nil {
		t.Fatal("auto off reported success")
	}
	if err := migrateAutomaticUpdates(deps, nil); err == nil {
		t.Fatal("migration reported success")
	}
}

func TestAutomaticServiceDropInWithoutMainFileIsReportedAndRefused(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	dropInDir := filepath.Join(deps.paths.systemdDir, autoServiceName+".d")
	if err := os.Mkdir(dropInDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dropInDir, "override.conf"), []byte("[Service]\nExecStart=/bin/true\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if check := unitsCheck(t, deps); check.Healthy || check.Message != automaticUnitsNotInstalledMessage {
		t.Fatalf("check=%+v", check)
	}
	if check := dropInsNotice(t, deps); !strings.Contains(check.Message, filepath.Join(dropInDir, "override.conf")) {
		t.Fatalf("drop-ins notice=%+v", check)
	}
	assertSchedulerChangesRefused(t, deps)
	if _, err := os.Stat(filepath.Join(deps.paths.systemdDir, autoServiceName)); !os.IsNotExist(err) {
		t.Fatalf("scheduler service was written: %v", err)
	}
}

func dropInsNotice(t *testing.T, deps autoUpdateDeps) doctorAutoCheck {
	t.Helper()
	for _, check := range doctorAutomaticUpdateChecks(deps, false) {
		if check.Name == "automatic-update drop-ins" {
			if !check.Notice || check.Healthy {
				t.Fatalf("drop-ins check is not a notice: %+v", check)
			}
			return check
		}
	}
	t.Fatal("no automatic-update drop-ins notice")
	return doctorAutoCheck{}
}

func TestAutomaticUnitDropInsSystemdReportsAreRefused(t *testing.T) {
	tests := []struct {
		name, unit, property, dropIn string
		set                          func(*fakeSystemd)
	}{
		{"runtime service drop-in changes the user", autoServiceName, "User", "/run/systemd/system.control/" + autoServiceName + ".d/50-User.conf", func(fake *fakeSystemd) {
			fake.running[autoServiceName] = map[string]string{"User": "nobody"}
		}},
		{"service drop-in adds a privileged prefix", autoServiceName, "ExecStart", "/run/systemd/system.control/" + autoServiceName + ".d/50-Exec.conf", func(fake *fakeSystemd) {
			fake.running[autoServiceName] = map[string]string{
				"ExecStartEx": "{ path=/usr/local/bin/anvil ; argv[]=/usr/local/bin/anvil upgrade auto run --policy=desired ; flags=privileged ; start_time=[n/a] ; stop_time=[n/a] ; pid=0 ; code=(null) ; status=0/0 }",
			}
		}},
		{"timer drop-in adds a boot schedule", autoTimerName, "TimersMonotonic", "/usr/lib/systemd/system/timer.d/10-override.conf", func(fake *fakeSystemd) {
			fake.running[autoTimerName] = map[string]string{"TimersMonotonic": "{ OnBootUSec=15min ; next_elapse=15min }"}
		}},
		{"timer drop-in starts another unit", autoTimerName, "Unit", "/usr/lib/systemd/system/timer.d/10-override.conf", func(fake *fakeSystemd) {
			fake.running[autoTimerName] = map[string]string{"Unit": "other.service"}
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			deps := healthyDoctorAutoDeps(t)
			fake := newFakeSystemd(deps.paths.systemdDir)
			fake.extraDropIns[test.unit] = test.dropIn
			test.set(fake)
			deps.unitInfo = fake.unitInfo
			check := unitsCheck(t, deps)
			want := test.unit + ": systemd runs it with a different " + test.property + " than the unit file (drop-ins: " + test.dropIn + ")"
			if check.Healthy || check.Message != want {
				t.Fatalf("check=%+v want %q", check, want)
			}
			assertSchedulerChangesRefused(t, deps)
		})
	}
}

func TestAutomaticUnitDropInsThatChangeNoReliedOnValueAreAccepted(t *testing.T) {
	for _, unit := range []string{autoServiceName, autoTimerName} {
		t.Run(unit, func(t *testing.T) {
			deps := healthyDoctorAutoDeps(t)
			dropInDir := filepath.Join(deps.paths.systemdDir, unit+".d")
			if err := os.Mkdir(dropInDir, 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dropInDir, "nice.conf"), []byte("[Service]\nNice=5\n"), 0644); err != nil {
				t.Fatal(err)
			}
			if check := unitsCheck(t, deps); !check.Healthy {
				t.Fatalf("check=%+v", check)
			}
			if check := dropInsNotice(t, deps); !strings.Contains(check.Message, unit+": "+filepath.Join(dropInDir, "nice.conf")) {
				t.Fatalf("drop-ins notice=%+v", check)
			}
			if _, err := enableAutomaticUpdates(defaultAutoUpdateDelay, deps); err != nil {
				t.Fatalf("auto on: %v", err)
			}
			if _, err := disableAutomaticUpdates(deps); err != nil {
				t.Fatalf("auto off: %v", err)
			}
			if err := migrateAutomaticUpdates(deps, nil); err != nil {
				t.Fatalf("migration: %v", err)
			}
		})
	}
}

func TestDoctorUnitsMessageMatchesTheProblem(t *testing.T) {
	deps := healthyDoctorAutoDeps(t)
	if err := os.Remove(filepath.Join(deps.paths.systemdDir, autoTimerName)); err != nil {
		t.Fatal(err)
	}
	if check := unitsCheck(t, deps); check.Healthy || check.Message != automaticUnitsNotInstalledMessage {
		t.Fatalf("missing timer check=%+v", check)
	}
	deps = healthyDoctorAutoDeps(t)
	fake := newFakeSystemd(deps.paths.systemdDir)
	fake.unitFileState[autoTimerName] = "disabled"
	deps.unitInfo = fake.unitInfo
	if check := unitsCheck(t, deps); check.Healthy || check.Message != automaticUnitsNotInstalledMessage {
		t.Fatalf("disabled timer check=%+v", check)
	}
	fake.unitFileState = map[string]string{}
	fake.failing[autoServiceName] = true
	if check := unitsCheck(t, deps); check.Healthy || check.Message != errAutomaticUnitQuery.Error() {
		t.Fatalf("query failure check=%+v", check)
	}
	assertSchedulerChangesRefused(t, deps)
}

func TestAutoOffWritesOffBeforeReportingRefusedSchedulerUnits(t *testing.T) {
	deps := healthyDoctorAutoDeps(t)
	dropInDir := filepath.Join(deps.paths.systemdDir, autoServiceName+".d")
	if err := os.Mkdir(dropInDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dropInDir, "override.conf"), []byte("[Service]\nExecStart=\nExecStart=/bin/true\n"), 0644); err != nil {
		t.Fatal(err)
	}
	_, err := disableAutomaticUpdates(deps)
	if err == nil || !strings.Contains(err.Error(), "desired policy is off, but scheduler reconciliation failed") {
		t.Fatalf("err=%v", err)
	}
	if desired := onlyDesiredPolicy(t, deps); desired.Enabled {
		t.Fatalf("desired=%+v", desired)
	}
}

func TestRootRefusesNodeUnitSystemdRunsDifferently(t *testing.T) {
	tests := []struct {
		name string
		set  func(*fakeSystemd, autoUpdateDeps)
	}{
		{"drop-in only systemd reports", func(fake *fakeSystemd, _ autoUpdateDeps) {
			fake.extraDropIns["anvil-a.service"] = "/run/systemd/system.control/anvil-a.service.d/50-BindPaths.conf"
		}},
		{"unit changed since load", func(fake *fakeSystemd, _ autoUpdateDeps) {
			fake.needReload["anvil-a.service"] = true
		}},
		{"running data directory differs", func(fake *fakeSystemd, deps autoUpdateDeps) {
			fake.running["anvil-a.service"] = map[string]string{"ReadWritePaths": filepath.Join(deps.scope.Path, "other")}
		}},
		{"fragment elsewhere", func(fake *fakeSystemd, _ autoUpdateDeps) {
			fake.running["anvil-a.service"] = map[string]string{"FragmentPath": "/usr/lib/systemd/system/anvil-a.service"}
		}},
		{"query fails", func(fake *fakeSystemd, _ autoUpdateDeps) {
			fake.failing["anvil-a.service"] = true
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			deps, _, _ := automaticTestDeps(t)
			fake := newFakeSystemd(deps.paths.systemdDir)
			test.set(fake, deps)
			deps.unitInfo = fake.unitInfo
			targets, reasons, err := scanRootAutoServiceTargets(deps)
			if len(targets) != 0 || (err == nil && reasons["anvil-a"] != updatepolicy.ReasonUnitUnrecognized) {
				t.Fatalf("targets=%+v reasons=%v err=%v", targets, reasons, err)
			}
			if _, err := enableAutomaticUpdates(defaultAutoUpdateDelay, deps); err == nil {
				t.Fatal("auto on reported success")
			}
			if _, statErr := os.Lstat(filepath.Join(deps.scope.Path, "data", updatepolicy.DesiredFileName)); !os.IsNotExist(statErr) {
				t.Fatalf("desired state was written: %v", statErr)
			}
		})
	}
}

func TestDaemonReportsUnitChangedForDropInAddedAnywhereSystemdLooks(t *testing.T) {
	tests := []struct{ name, dir string }{
		{"none", ""},
		{"runtime control", "run/systemd/system.control/anvil-a.service.d"},
		{"persistent control", "etc/systemd/system.control/anvil-a.service.d"},
		{"transient", "run/systemd/transient/anvil-a.service.d"},
		{"dash prefix", "run/systemd/system/anvil-.service.d"},
		{"dash prefix in etc", "etc/systemd/system/anvil-.service.d"},
		{"type-wide vendor", "usr/lib/systemd/system/service.d"},
		{"type-wide local", "usr/local/lib/systemd/system/service.d"},
		{"legacy vendor path", "lib/systemd/system/anvil-a.service.d"},
		{"generator", "run/systemd/generator.late/anvil-a.service.d"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			deps, _, _ := automaticTestDeps(t)
			root := deps.scope.Path
			deps = rootedSystemdDeps(t, deps)
			if targets, _, err := scanRootAutoServiceTargets(deps); err != nil || len(targets) != 1 {
				t.Fatalf("root targets=%+v err=%v", targets, err)
			}
			if test.dir != "" {
				if err := os.MkdirAll(filepath.Join(root, test.dir), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, test.dir, "50-later.conf"), []byte("[Service]\nNice=5\n"), 0644); err != nil {
					t.Fatal(err)
				}
			}
			_, refusal := daemonNodeTarget(deps, filepath.Join(root, "data"))
			if test.dir == "" {
				if refusal != nil {
					t.Fatalf("refusal=%+v", refusal)
				}
				return
			}
			if refusal == nil || refusal.code != updatepolicy.ReasonUnitChanged {
				t.Fatalf("refusal=%+v", refusal)
			}
		})
	}
}

// rootedSystemdDeps moves the node unit into a test-rooted standard unit
// directory, so every system unit directory systemd searches is under the
// test root.
func rootedSystemdDeps(t *testing.T, deps autoUpdateDeps) autoUpdateDeps {
	t.Helper()
	systemdDir := filepath.Join(deps.scope.Path, "etc", "systemd", "system")
	if err := os.MkdirAll(systemdDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(deps.paths.systemdDir, "anvil-a.service"), filepath.Join(systemdDir, "anvil-a.service")); err != nil {
		t.Fatal(err)
	}
	deps.paths.systemdDir = systemdDir
	deps.unitInfo = newFakeSystemd(systemdDir).unitInfo
	return deps
}
