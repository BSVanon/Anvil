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

// A marked unit with other text is replaced before its systemd values can be
// judged, so they are judged after the write: when systemd then runs it as
// another user or has not loaded what was written, the install is refused and
// the earlier files are put back.
func TestInstallDoctorObserveUnitsChecksWhatSystemdRunsAfterTheWrite(t *testing.T) {
	const marker = "# Managed by anvil (doctor observation). Do not edit.\n"
	olderService := marker + "[Unit]\nDescription=Anvil doctor root observation\n\n[Service]\nType=oneshot\n" +
		"ExecStart=/usr/local/bin/anvil doctor --write-root-observation\n"
	olderTimer := marker + "[Unit]\nDescription=Anvil doctor root observation timer\n\n[Timer]\nOnBootSec=2min\n" +
		"OnUnitActiveSec=15min\n\n[Install]\nWantedBy=timers.target\n"
	// What systemd runs changes when it reloads the files this release wrote,
	// so nothing is wrong before the write.
	cases := map[string]func(fake *fakeSystemd){
		"runs as another user": func(fake *fakeSystemd) {
			fake.running[doctorObserveServiceName] = map[string]string{"User": "nobody"}
		},
		"not loaded as written": func(fake *fakeSystemd) {
			fake.needReload[doctorObserveServiceName] = true
		},
	}
	for name, afterReload := range cases {
		t.Run(name, func(t *testing.T) {
			deps, fake, recorder := doctorObserveDeps(t)
			writeUnitFile(t, deps.paths.systemdDir, doctorObserveServiceName, olderService)
			writeUnitFile(t, deps.paths.systemdDir, doctorObserveTimerName, olderTimer)
			deps.systemctl = func(args ...string) (string, error) {
				_, _ = recorder.run(args...)
				if len(args) > 0 && args[0] == "daemon-reload" && len(recorder.calls) == 1 {
					afterReload(fake) // the first reload loads what was just written
				}
				return "", nil
			}
			err := installDoctorObserveUnits(deps)
			if err == nil {
				t.Fatal("a unit systemd does not run as written was accepted")
			}
			t.Logf("refused: %v", err)
			for unit, want := range map[string]string{doctorObserveServiceName: olderService, doctorObserveTimerName: olderTimer} {
				raw, err := os.ReadFile(filepath.Join(deps.paths.systemdDir, unit))
				if err != nil || string(raw) != want {
					t.Errorf("%s was not put back: %q %v", unit, raw, err)
				}
			}
			for _, call := range recorder.calls {
				if strings.HasPrefix(call, "enable") {
					t.Errorf("the timer was enabled after a refusal: %v", recorder.calls)
				}
			}
		})
	}
}
