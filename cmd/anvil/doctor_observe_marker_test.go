//go:build unix

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A unit an earlier (or later) release wrote carries anvil's marker line, so
// this release replaces it even though the text differs; a unit without the
// marker at that name is still refused as foreign.
func TestInstallDoctorObserveUnitsReplacesItsOwnMarkedUnits(t *testing.T) {
	const marker = "# Managed by anvil (doctor observation). Do not edit.\n"
	olderService := marker + "[Unit]\nDescription=Anvil doctor root observation\n\n[Service]\nType=oneshot\n" +
		"ExecStart=/usr/local/bin/anvil doctor --write-root-observation\n"
	olderTimer := marker + "[Unit]\nDescription=Anvil doctor root observation timer\n\n[Timer]\nOnBootSec=2min\n" +
		"OnUnitActiveSec=15min\n\n[Install]\nWantedBy=timers.target\n"
	deps, _, recorder := doctorObserveDeps(t)
	writeUnitFile(t, deps.paths.systemdDir, doctorObserveServiceName, olderService)
	writeUnitFile(t, deps.paths.systemdDir, doctorObserveTimerName, olderTimer)
	if err := installDoctorObserveUnits(deps); err != nil {
		t.Fatalf("a marked unit from another release was refused: %v", err)
	}
	for name, want := range map[string]string{doctorObserveServiceName: renderDoctorObserveService(), doctorObserveTimerName: renderDoctorObserveTimer()} {
		raw, err := os.ReadFile(filepath.Join(deps.paths.systemdDir, name))
		if err != nil || string(raw) != want {
			t.Fatalf("%s was not replaced: %q %v", name, raw, err)
		}
		if !strings.HasPrefix(want, marker) {
			t.Fatalf("%s does not start with the marker", name)
		}
	}
	if got := strings.Join(recorder.calls, "|"); got != "daemon-reload|enable --now "+doctorObserveTimerName {
		t.Fatalf("systemctl calls = %q", got)
	}

	for _, name := range []string{doctorObserveServiceName, doctorObserveTimerName} {
		t.Run("unmarked "+name, func(t *testing.T) {
			deps, _, recorder := doctorObserveDeps(t)
			unmarked := strings.TrimPrefix(olderService, marker)
			if name == doctorObserveTimerName {
				unmarked = strings.TrimPrefix(olderTimer, marker)
			}
			writeUnitFile(t, deps.paths.systemdDir, name, unmarked)
			before := snapshotUnitDir(t, deps.paths.systemdDir)
			if err := installDoctorObserveUnits(deps); err == nil {
				t.Fatal("an unmarked unit was replaced")
			}
			if len(recorder.calls) != 0 || snapshotUnitDir(t, deps.paths.systemdDir) != before {
				t.Fatalf("a refusal changed something: %v", recorder.calls)
			}
		})
	}
	t.Run("marker not on the first line", func(t *testing.T) {
		deps, _, _ := doctorObserveDeps(t)
		writeUnitFile(t, deps.paths.systemdDir, doctorObserveServiceName, "[Unit]\n"+marker+"[Service]\nExecStart=/usr/bin/true\n")
		if err := installDoctorObserveUnits(deps); err == nil {
			t.Fatal("a marker below the first line made the unit replaceable")
		}
	})
}
