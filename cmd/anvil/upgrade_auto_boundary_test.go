//go:build linux

package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/updatepolicy"
	"golang.org/x/sys/unix"
)

func TestUnitDiscoveryRefusesUntrustedUnitFilesAndOverrides(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*testing.T, autoUpdateDeps, string)
	}{
		{"linked unit", func(t *testing.T, deps autoUpdateDeps, unitPath string) {
			raw, err := os.ReadFile(unitPath)
			if err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(filepath.Dir(deps.paths.systemdDir), "unit-target")
			if err := os.WriteFile(target, raw, 0644); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(unitPath); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, unitPath); err != nil {
				t.Fatal(err)
			}
		}},
		{"group-writable unit", func(t *testing.T, _ autoUpdateDeps, unitPath string) {
			if err := os.Chmod(unitPath, 0666); err != nil {
				t.Fatal(err)
			}
		}},
		{"sensitive drop-in", func(t *testing.T, _ autoUpdateDeps, unitPath string) {
			dropIn := unitPath + ".d"
			if err := os.Mkdir(dropIn, 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dropIn, "override.conf"), []byte("[Service]\nExecStart=/bin/false\n"), 0644); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			deps, _, _ := automaticTestDeps(t)
			unitPath := filepath.Join(deps.paths.systemdDir, "anvil-a.service")
			test.mutate(t, deps, unitPath)
			targets, reasons, err := scanRootAutoServiceTargets(deps)
			if err != nil || len(targets) != 0 || reasons["anvil-a"] != updatepolicy.ReasonUnitUnrecognized {
				t.Fatalf("targets=%+v reasons=%v err=%v", targets, reasons, err)
			}
		})
	}
}

// Drop-in directories that change no relied-on value are accepted: root
// judges the values systemd runs the unit with, not whether drop-ins exist.
func TestUnitDiscoveryAcceptsDropInDirectoriesThatChangeNothingReliedOn(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*testing.T, autoUpdateDeps, string)
	}{
		{"empty drop-in directory", func(t *testing.T, _ autoUpdateDeps, unitPath string) {
			if err := os.Mkdir(unitPath+".d", 0755); err != nil {
				t.Fatal(err)
			}
		}},
		{"type-wide drop-in directory", func(t *testing.T, deps autoUpdateDeps, _ string) {
			if err := os.Mkdir(filepath.Join(deps.paths.systemdDir, "service.d"), 0755); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			deps, _, _ := automaticTestDeps(t)
			unitPath := filepath.Join(deps.paths.systemdDir, "anvil-a.service")
			test.mutate(t, deps, unitPath)
			targets, reasons, err := scanRootAutoServiceTargets(deps)
			if err != nil || len(targets) != 1 || len(reasons) != 0 {
				t.Fatalf("targets=%+v reasons=%v err=%v", targets, reasons, err)
			}
		})
	}
}

func TestAutomaticStateWriterRefusesLinkedParentWithoutChangingTarget(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	target := filepath.Join(deps.scope.Path, "state-target")
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(deps.scope.Path, "state-link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	err := writeAutoUpdateStateFile(filepath.Join(link, "state.json"), autoUpdateState{}, deps.scope)
	if !errors.Is(err, updatepolicy.ErrUnsafeStatusDir) {
		t.Fatalf("err=%v", err)
	}
	info, statErr := os.Stat(target)
	if statErr != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("target mode=%v err=%v", info.Mode().Perm(), statErr)
	}
	entries, readErr := os.ReadDir(target)
	if readErr != nil || len(entries) != 0 {
		t.Fatalf("target entries=%v err=%v", entries, readErr)
	}
}

func TestAutoOffReleasesUpgradeLockWhenDataDirectoryStaysBusy(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	targets, _, err := scanRootAutoServiceTargets(deps)
	if err != nil || len(targets) != 1 {
		t.Fatalf("targets=%v err=%v", targets, err)
	}
	fd, err := unix.Open(targets[0].DataDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	if err := unix.Flock(fd, unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	held := false
	deps.lock = func(string) (func(), bool, error) {
		if held {
			return func() {}, false, nil
		}
		held = true
		return func() { held = false }, true, nil
	}
	started := time.Now()
	_, err = disableAutomaticUpdates(deps)
	if !errors.Is(err, updatepolicy.ErrDataDirectoryBusy) || held || time.Since(started) > 6*time.Second {
		t.Fatalf("err=%v lock_held=%v elapsed=%s", err, held, time.Since(started))
	}
}

func TestAutoOffReportsDesiredPolicyWhenSchedulerReconciliationFails(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	deps.systemctl = func(args ...string) (string, error) {
		if len(args) > 0 && args[0] == "enable" {
			return "", errors.New("failed")
		}
		return "", nil
	}
	_, err := disableAutomaticUpdates(deps)
	if err == nil || !strings.Contains(err.Error(), "desired policy is off") {
		t.Fatalf("err=%v", err)
	}
	candidates, _ := readAutomaticPolicies(deps)
	if len(candidates) != 1 || candidates[0].Desired.Enabled {
		t.Fatalf("desired policy=%+v", candidates)
	}
}

func TestPolicyRunFailsWhenObservationCannotBeWritten(t *testing.T) {
	deps, _, now := automaticTestDeps(t)
	targets, _, _ := scanRootAutoServiceTargets(deps)
	writeTargetDesired(t, targets[0], updatepolicy.Desired{DelaySeconds: 1, Generation: 1, UpdatedAt: now.Unix()})
	makeObservedParentLink(t, deps)
	result := automaticPolicyRun(nil, deps)
	if result.Result != "failed" || result.Message != "write observed state" || automaticRunExitCode(result) != 1 {
		t.Fatalf("result=%+v exit=%d", result, automaticRunExitCode(result))
	}
}

func TestPolicyRunKeepsInstalledResultWhenObservationCannotBeWritten(t *testing.T) {
	deps, _, now := automaticTestDeps(t)
	targets, _, _ := scanRootAutoServiceTargets(deps)
	writeTargetDesired(t, targets[0], updatepolicy.Desired{Enabled: true, DelaySeconds: 0, Generation: 1, UpdatedAt: now.Unix()})
	makeObservedParentLink(t, deps)
	result := automaticPolicyRun(nil, deps)
	if result.Result != "installed" && result.Result != "installed_with_warnings" {
		t.Fatalf("result=%+v", result)
	}
}

func TestInvalidDesiredSentinelReachesNoRootOutput(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	targets, _, _ := scanRootAutoServiceTargets(deps)
	const sentinel = "DO_NOT_COPY_THIS_DESIRED_VALUE"
	bad := `{"enabled":true,"delay_seconds":1,"generation":1,"updated_at":0,"extra":"` + sentinel + `"}`
	if err := os.WriteFile(filepath.Join(targets[0].DataDir, updatepolicy.DesiredFileName), []byte(bad), 0600); err != nil {
		t.Fatal(err)
	}
	readEnd, writeEnd, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	originalStderr := os.Stderr
	os.Stderr = writeEnd
	result := automaticPolicyRun(nil, deps)
	_ = writeEnd.Close()
	os.Stderr = originalStderr
	stderr, readErr := io.ReadAll(readEnd)
	_ = readEnd.Close()
	if readErr != nil {
		t.Fatal(readErr)
	}
	observed, err := os.ReadFile(deps.paths.observedPath)
	if err != nil {
		t.Fatal(err)
	}
	state, stateErr := os.ReadFile(deps.paths.statePath)
	if stateErr != nil && !os.IsNotExist(stateErr) {
		t.Fatal(stateErr)
	}
	for name, output := range map[string][]byte{"observed": observed, "state": state, "stderr": stderr} {
		if strings.Contains(string(output), sentinel) {
			t.Fatalf("%s copied sentinel: %q", name, output)
		}
	}
	if result.Result != updatepolicy.ReasonInvalid {
		t.Fatalf("result=%+v", result)
	}
}

func makeObservedParentLink(t *testing.T, deps autoUpdateDeps) {
	t.Helper()
	target := filepath.Join(deps.scope.Path, "observed-target")
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Dir(deps.paths.observedPath)); err != nil {
		t.Fatal(err)
	}
}
