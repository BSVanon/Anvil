//go:build unix

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/doctor"
)

// firstObservationDeps is the healthy box with a fake systemd that serves the
// observation units, and a record of the systemctl calls.
func firstObservationDeps(t *testing.T) (rootDoctorDeps, rootDoctorNode, *recordedSystemctl) {
	t.Helper()
	deps, node := healthyRootDoctorDeps(t)
	deps.auto.unitInfo = newFakeSystemd(deps.auto.paths.systemdDir).unitInfo
	recorder := &recordedSystemctl{}
	previous := deps.auto.systemctl
	deps.auto.systemctl = func(args ...string) (string, error) {
		_, _ = recorder.run(args...)
		return previous(args...)
	}
	return deps, node, recorder
}

// The deploy path writes each node's file as soon as the units are in place,
// so a fresh box does not wait for the timer's first run.
func TestDeployInstallWritesTheFirstObservationAtOnce(t *testing.T) {
	deps, node, recorder := firstObservationDeps(t)
	if err := installDoctorObserveUnitsAndObserve(deps, rootWriterNow); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(recorder.calls, "|"), "enable --now "+doctorObserveTimerName) {
		t.Fatalf("timer not enabled: %v", recorder.calls)
	}
	file, _, _ := readWrittenRootObservation(t, doctor.RootObservationPath(deps.observationDir, node.ConfigPath))
	if file.GeneratedAt != rootWriterNow.Unix() || len(file.Results) != 12 {
		t.Fatalf("first observation = %+v", file)
	}
}

// Units refused: nothing is written, and the refusal is reported.
func TestDeployInstallWritesNothingWhenTheUnitsAreRefused(t *testing.T) {
	deps, node, _ := firstObservationDeps(t)
	writeUnitFile(t, deps.auto.paths.systemdDir, doctorObserveServiceName, "[Service]\nExecStart=/usr/bin/true\n")
	if err := installDoctorObserveUnitsAndObserve(deps, rootWriterNow); err == nil {
		t.Fatal("a foreign unit was accepted")
	}
	if _, err := os.Lstat(doctor.RootObservationPath(deps.observationDir, node.ConfigPath)); !os.IsNotExist(err) {
		t.Fatalf("a file was written after a refusal: %v", err)
	}
}

// The upgrade's root doctor --yes installs the units and then writes the
// files in the same run, printing nothing on standard output.
func TestRootDoctorYesInstallsTheUnitsAndWritesAtOnce(t *testing.T) {
	deps, node, _ := firstObservationDeps(t)
	previousUID, previousProvider, previousSupported := effectiveUID, rootDoctorDepsProvider, rootObservationSupported
	effectiveUID = func() int { return 0 }
	rootDoctorDepsProvider = func() rootDoctorDeps { return deps }
	rootObservationSupported = true
	t.Cleanup(func() {
		effectiveUID, rootDoctorDepsProvider, rootObservationSupported = previousUID, previousProvider, previousSupported
	})
	out := captureStdout(t, func() { finishDoctorRootObservation(true) })
	if out != "" {
		t.Fatalf("stdout = %q", out)
	}
	for _, name := range []string{doctorObserveServiceName, doctorObserveTimerName} {
		if _, err := os.Stat(filepath.Join(deps.auto.paths.systemdDir, name)); err != nil {
			t.Fatalf("%s not installed: %v", name, err)
		}
	}
	if file, _, _ := readWrittenRootObservation(t, doctor.RootObservationPath(deps.observationDir, node.ConfigPath)); len(file.Results) != 12 {
		t.Fatalf("observation = %+v", file)
	}
}

// The deploy's automatic-update step installs the observation units and
// writes each node's first file in the same step, not at the timer's first run.
func TestDeployAutomaticUpdateStepWritesTheFirstObservation(t *testing.T) {
	deps, node, _ := firstObservationDeps(t)
	savedAuto, savedRoot := deployAutoUpdateDeps, deployRootDoctorDeps
	deployAutoUpdateDeps = func() autoUpdateDeps { return deps.auto }
	deployRootDoctorDeps = func(autoUpdateDeps) rootDoctorDeps { return deps }
	t.Cleanup(func() { deployAutoUpdateDeps, deployRootDoctorDeps = savedAuto, savedRoot })
	_ = deployAutoUpdateConfigureLocked(nil, false) // the policy outcome is not this test's concern
	path := doctor.RootObservationPath(deps.observationDir, node.ConfigPath)
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("the deploy step wrote no first observation: %v", err)
	}
}

func TestUpgradeDoctorObservationWriteCount(t *testing.T) {
	for _, tc := range []struct {
		name     string
		commands [][]string
	}{
		{"automatic", [][]string{{"--yes", "--upgrade-journal"}, {"--report-json", "--upgrade-journal"}}},
		{"manual", [][]string{{"--yes"}}},
		{"operator report", [][]string{{"--report-json"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps, node, _ := firstObservationDeps(t)
			writes := 0
			probe := deps.binaryVersion
			deps.binaryVersion = func() string { writes++; return probe() }
			useUpgradeObservationDeps(t, deps)
			for _, args := range tc.commands {
				finishDoctorCommandObservation(parseDoctorOptions(args))
			}
			if writes != 1 {
				t.Fatalf("observation write attempts = %d, want 1", writes)
			}
			readWrittenRootObservation(t, doctor.RootObservationPath(deps.observationDir, node.ConfigPath))
		})
	}
}

func TestUpgradeDoctorObservationReadOnlyJournal(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write to the read-only fixture directory")
	}
	deps, _, _ := firstObservationDeps(t)
	useUpgradeObservationDeps(t, deps)
	if err := os.MkdirAll(deps.observationDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(deps.observationDir, 0555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(deps.observationDir, 0755)
	captured := captureUpgradeJournal(t, func() {
		finishDoctorCommandObservation(parseDoctorOptions([]string{"--yes", "--upgrade-journal"}))
	})
	journal := captureUpgradeJournal(t, func() { printUpgradeObservationWarnings([]byte(captured)) })
	if !strings.Contains(journal, "doctor root observation failed (error_class=permission)") ||
		strings.Contains(journal, deps.observationDir) || strings.Contains(journal, "anvil-a.service") {
		t.Fatalf("journal = %q", journal)
	}
}

func useUpgradeObservationDeps(t *testing.T, deps rootDoctorDeps) {
	t.Helper()
	uid, provider, supported := effectiveUID, rootDoctorDepsProvider, rootObservationSupported
	t.Cleanup(func() { effectiveUID, rootDoctorDepsProvider, rootObservationSupported = uid, provider, supported })
	effectiveUID = func() int { return 0 }
	rootDoctorDepsProvider = func() rootDoctorDeps { return deps }
	rootObservationSupported = true
}
