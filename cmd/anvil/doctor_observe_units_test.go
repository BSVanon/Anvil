//go:build unix

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDoctorObserveUnitTextsArePinned(t *testing.T) {
	const service = "# Managed by anvil (doctor observation). Do not edit.\n" +
		"[Unit]\n" +
		"Description=Anvil doctor root observation\n\n" +
		"[Service]\n" +
		"Type=oneshot\n" +
		"ExecStart=/usr/local/bin/anvil doctor --write-root-observation\n" +
		"ProtectSystem=strict\n" +
		"ReadWritePaths=/run/anvil_doctor\n" +
		"RuntimeDirectory=anvil_doctor\n" +
		"RuntimeDirectoryMode=0755\n" +
		"RuntimeDirectoryPreserve=yes\n" +
		"NoNewPrivileges=yes\n" +
		"PrivateTmp=yes\n" +
		"TimeoutStartSec=5min\n"
	const timer = "# Managed by anvil (doctor observation). Do not edit.\n" +
		"[Unit]\n" +
		"Description=Anvil doctor root observation timer\n\n" +
		"[Timer]\n" +
		"OnActiveSec=1min\n" +
		"OnBootSec=2min\n" +
		"OnUnitActiveSec=15min\n" +
		"RandomizedDelaySec=60\n\n" +
		"[Install]\n" +
		"WantedBy=timers.target\n"
	if got := renderDoctorObserveService(); got != service {
		t.Fatalf("service text:\n%s", got)
	}
	if got := renderDoctorObserveTimer(); got != timer {
		t.Fatalf("timer text:\n%s", got)
	}
	if strings.HasPrefix(doctorObserveServiceName, "anvil-") || strings.HasPrefix(doctorObserveTimerName, "anvil-") {
		t.Fatal("an observation unit name matches the anvil-*.service node pattern")
	}
}

type recordedSystemctl struct{ calls []string }

func (r *recordedSystemctl) run(args ...string) (string, error) {
	r.calls = append(r.calls, strings.Join(args, " "))
	return "", nil
}

func doctorObserveDeps(t *testing.T) (autoUpdateDeps, *fakeSystemd, *recordedSystemctl) {
	t.Helper()
	deps, _, _ := automaticTestDeps(t)
	fake := newFakeSystemd(deps.paths.systemdDir)
	deps.unitInfo = fake.unitInfo
	recorder := &recordedSystemctl{}
	deps.systemctl = recorder.run
	return deps, fake, recorder
}

func TestInstallDoctorObserveUnitsInstallsOnceAndThenChangesNothing(t *testing.T) {
	deps, _, recorder := doctorObserveDeps(t)
	if err := installDoctorObserveUnits(deps); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{doctorObserveServiceName: renderDoctorObserveService(), doctorObserveTimerName: renderDoctorObserveTimer()} {
		path := filepath.Join(deps.paths.systemdDir, name)
		raw, err := os.ReadFile(path)
		info, statErr := os.Stat(path)
		if err != nil || statErr != nil || string(raw) != want || info.Mode().Perm() != 0o644 {
			t.Fatalf("%s: %q %v %v", name, raw, err, info)
		}
	}
	if got := strings.Join(recorder.calls, "|"); got != "daemon-reload|enable --now "+doctorObserveTimerName {
		t.Fatalf("systemctl calls = %q", got)
	}
	before := unitFileTimes(t, deps.paths.systemdDir)
	recorder.calls = nil
	if err := installDoctorObserveUnits(deps); err != nil {
		t.Fatal(err)
	}
	if len(recorder.calls) != 0 {
		t.Fatalf("a box that already has the units saw systemctl %v", recorder.calls)
	}
	if after := unitFileTimes(t, deps.paths.systemdDir); after != before {
		t.Fatalf("unit files changed: %s -> %s", before, after)
	}
}

func unitFileTimes(t *testing.T, dir string) string {
	t.Helper()
	var parts []string
	for _, name := range []string{doctorObserveServiceName, doctorObserveTimerName} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		parts = append(parts, name+"@"+info.ModTime().String())
	}
	return strings.Join(parts, ",")
}

func TestInstallDoctorObserveUnitsEnablesADisabledTimer(t *testing.T) {
	deps, fake, recorder := doctorObserveDeps(t)
	if err := installDoctorObserveUnits(deps); err != nil {
		t.Fatal(err)
	}
	fake.unitFileState[doctorObserveTimerName] = "disabled"
	recorder.calls = nil
	if err := installDoctorObserveUnits(deps); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(recorder.calls, "|"); got != "enable --now "+doctorObserveTimerName {
		t.Fatalf("systemctl calls = %q", got)
	}
}

func TestInstallDoctorObserveUnitsRefusesAUnitItDidNotWrite(t *testing.T) {
	cases := map[string]func(t *testing.T, deps autoUpdateDeps, fake *fakeSystemd){
		"foreign service file": func(t *testing.T, deps autoUpdateDeps, _ *fakeSystemd) {
			writeUnitFile(t, deps.paths.systemdDir, doctorObserveServiceName, "[Service]\nExecStart=/usr/bin/true\n")
		},
		"foreign timer file": func(t *testing.T, deps autoUpdateDeps, _ *fakeSystemd) {
			writeUnitFile(t, deps.paths.systemdDir, doctorObserveTimerName, "[Timer]\nOnCalendar=hourly\n")
		},
		"service run as another user": func(t *testing.T, deps autoUpdateDeps, fake *fakeSystemd) {
			writeUnitFile(t, deps.paths.systemdDir, doctorObserveServiceName, renderDoctorObserveService())
			fake.running[doctorObserveServiceName] = map[string]string{"User": "nobody"}
		},
		"timer starting another unit": func(t *testing.T, deps autoUpdateDeps, fake *fakeSystemd) {
			writeUnitFile(t, deps.paths.systemdDir, doctorObserveTimerName, renderDoctorObserveTimer())
			fake.running[doctorObserveTimerName] = map[string]string{"Unit": "other.service"}
		},
		"changed since systemd loaded it": func(t *testing.T, deps autoUpdateDeps, fake *fakeSystemd) {
			writeUnitFile(t, deps.paths.systemdDir, doctorObserveServiceName, renderDoctorObserveService())
			fake.needReload[doctorObserveServiceName] = true
		},
	}
	for name, prepare := range cases {
		t.Run(name, func(t *testing.T) {
			deps, fake, recorder := doctorObserveDeps(t)
			prepare(t, deps, fake)
			before := snapshotUnitDir(t, deps.paths.systemdDir)
			if err := installDoctorObserveUnits(deps); err == nil {
				t.Fatal("an unexpected unit was accepted")
			}
			if len(recorder.calls) != 0 {
				t.Fatalf("systemctl calls after a refusal: %v", recorder.calls)
			}
			if after := snapshotUnitDir(t, deps.paths.systemdDir); after != before {
				t.Fatalf("unit directory changed after a refusal:\n%s\n%s", before, after)
			}
		})
	}
}

func writeUnitFile(t *testing.T, dir, name, contents string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
}

func snapshotUnitDir(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var parts []string
	for _, entry := range entries {
		raw, _ := os.ReadFile(filepath.Join(dir, entry.Name()))
		parts = append(parts, entry.Name()+"="+string(raw))
	}
	return strings.Join(parts, "\n")
}

// The observation service runs the anvil binary, so it must stay outside every
// anvil-*.service enumeration: node judgment and the unit rewrites.
func TestDoctorObserveUnitsAreNotNodeUnits(t *testing.T) {
	deps, _, _ := doctorObserveDeps(t)
	if err := installDoctorObserveUnits(deps); err != nil {
		t.Fatal(err)
	}
	judgments, err := inspectNodeUnits(deps, false)
	if err != nil || len(judgments) != 1 || judgments[0].Service != "anvil-a" {
		t.Fatalf("judgments = %+v err=%v", judgments, err)
	}
	ensureExecStartPreHookIn(deps.paths.systemdDir)
	ensurePrivateTmpIn(deps.paths.systemdDir)
	ensureGatewayCapabilitiesIn(deps.paths.systemdDir)
	for name, want := range map[string]string{doctorObserveServiceName: renderDoctorObserveService(), doctorObserveTimerName: renderDoctorObserveTimer()} {
		if raw, err := os.ReadFile(filepath.Join(deps.paths.systemdDir, name)); err != nil || string(raw) != want {
			t.Fatalf("a unit rewrite changed %s: %q %v", name, raw, err)
		}
	}
}
