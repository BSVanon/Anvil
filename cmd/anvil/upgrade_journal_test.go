package main

import (
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

func captureUpgradeJournal(t *testing.T, run func()) string {
	t.Helper()
	output, err := os.CreateTemp(t.TempDir(), "journal")
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	oldOut, oldErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = output, output
	defer func() { os.Stdout, os.Stderr = oldOut, oldErr }()
	run()
	if _, err := output.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(output)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestPostUpgradeDoctorJournal(t *testing.T) {
	const private = "/etc/private/node.toml wss://seed.invalid/private/path 192.0.2.20:8333 raw-doctor-error"
	for _, automatic := range []bool{true, false} {
		t.Run(fmt.Sprint(automatic), func(t *testing.T) {
			dir := t.TempDir()
			binary, calls := filepath.Join(dir, "doctor"), filepath.Join(dir, "calls")
			t.Setenv("DOCTOR_TEST_CALLS", calls)
			script := `#!/bin/sh
printf '%s\n' "$*" >> "$DOCTOR_TEST_CALLS"
echo 'stderr: ` + private + `' >&2
case "$2" in
--yes)
    echo 'stdout: ` + private + `'
    if [ "$3" = --upgrade-journal ]; then
        echo 'anvil-upgrade-observation: doctor observation units (permission)' >&2
        echo 'anvil-upgrade-observation: doctor root observation (/private/injected)' >&2
    fi
    exit 7 ;;
--report-json) echo '{"healthy":false,"results":[{"section":"wallet","id":"wallet.responding","status":"warn","summary":"` + private + `"},{"section":"wallet","id":"wallet.balance","status":"ok","fields":{"value":"` + private + `"}}]}' ;;
esac
`
			if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			out := captureUpgradeJournal(t, func() {
				if !runPostUpgradeDoctor(binary, automatic, 5*time.Second) {
					t.Error("repair exit failure did not set doctor warnings")
				}
			})
			ran, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}
			if automatic {
				for _, value := range strings.Fields(private) {
					if strings.Contains(out, value) {
						t.Errorf("journal exposed %q: %q", value, out)
					}
				}
				for _, want := range []string{"exit_code=7", "id=wallet.responding status=warn", "sudo anvil doctor", "doctor observation units failed (error_class=permission)"} {
					if !strings.Contains(out, want) {
						t.Errorf("journal lacks %q: %q", want, out)
					}
				}
				if strings.Contains(out, "wallet.balance") || strings.Contains(out, "/private/injected") {
					t.Errorf("journal included an OK row or invalid class: %q", out)
				}
				if string(ran) != "doctor --yes --upgrade-journal\ndoctor --report-json --upgrade-journal\n" {
					t.Errorf("doctor calls = %q", ran)
				}
			} else if string(ran) != "doctor --yes\n" || !strings.Contains(out, "stdout: "+private) || !strings.Contains(out, "stderr: "+private) ||
				!strings.Contains(out, "reported unresolved issues: exit status 7") {
				t.Errorf("manual terminal = %q, doctor calls = %q", out, ran)
			}
		})
	}
}

func TestPostUpgradeDoctorJournalSidecarIDs(t *testing.T) {
	const private = "journal-private-sidecar"
	for _, automatic := range []bool{true, false} {
		t.Run(fmt.Sprint(automatic), func(t *testing.T) {
			dir := t.TempDir()
			binary, calls := filepath.Join(dir, "doctor"), filepath.Join(dir, "calls")
			t.Setenv("DOCTOR_TEST_CALLS", calls)
			script := `#!/bin/sh
printf '%s\n' "$*" >> "$DOCTOR_TEST_CALLS"
case "$2" in
--yes) echo 'sidecar.` + private + ` unhealthy' ;;
--report-json) cat <<'EOF'
{"results":[
  {"section":"sidecar","id":"sidecar.` + private + `","status":"warn"},
  {"section":"sidecar","id":"sidecar.` + private + `-two","status":"warn"},
  {"section":"sidecar","id":"sidecar.` + private + `-ok","status":"ok"},
  {"section":"sidecar","id":"sidecar.state_file","status":"warn"},
  {"section":"config","id":"config.declared_topic","status":"fail"}
]}
EOF
;;
*) exit 1 ;;
esac
`
			if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			out := captureUpgradeJournal(t, func() {
				if runPostUpgradeDoctor(binary, automatic, 5*time.Second) {
					t.Error("non-OK report rows changed the successful repair outcome")
				}
			})
			ran, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}
			if !automatic {
				if string(ran) != "doctor --yes\n" || !strings.Contains(out, "sidecar."+private+" unhealthy") {
					t.Errorf("manual terminal = %q, doctor calls = %q", out, ran)
				}
				return
			}
			if string(ran) != "doctor --yes --upgrade-journal\ndoctor --report-json --upgrade-journal\n" {
				t.Errorf("doctor calls = %q", ran)
			}
			if strings.Contains(out, private) {
				t.Errorf("journal exposed a sidecar name: %q", out)
			}
			if strings.Count(out, "doctor: section=sidecar id=") != 3 ||
				strings.Count(out, "doctor: section=sidecar id=sidecar.configured_entry status=warn\n") != 2 ||
				!strings.Contains(out, "doctor: section=sidecar id=sidecar.state_file status=warn\n") ||
				!strings.Contains(out, "doctor: section=config id=config.declared_topic status=fail\n") {
				t.Errorf("journal has unexpected doctor rows: %q", out)
			}
		})
	}
}

func TestPostUpgradeDoctorJournalReportFailure(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
	}{
		{"parse", "echo 'raw /private/report error'", "invalid_report error_class=other"},
		{"labels", `echo '{"results":[{"section":"wallet","id":"/private/report","status":"warn"}]}'`, "invalid_report error_class=other"},
		{"overflow", "head -c 300000 /dev/zero | tr '\\000' a", "invalid_report error_class=other"},
		{"exit", "echo 'raw /private/report error' >&2; exit 3", "exit_code=3"},
		{"timeout", "exec sleep 15", "error_class=timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			binary, calls := filepath.Join(dir, "doctor"), filepath.Join(dir, "calls")
			t.Setenv("DOCTOR_TEST_CALLS", calls)
			script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$DOCTOR_TEST_CALLS\"\n[ \"$2\" = --yes ] && exit 0\n" + tc.body + "\n"
			if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			out := captureUpgradeJournal(t, func() {
				if runPostUpgradeDoctor(binary, true, time.Second) {
					t.Error("report failure changed the successful repair outcome")
				}
			})
			ran, err := os.ReadFile(calls)
			if err != nil || string(ran) != "doctor --yes --upgrade-journal\ndoctor --report-json --upgrade-journal\n" ||
				strings.Contains(out, "/private/report") || !strings.Contains(out, "report unavailable ("+tc.want+")") {
				t.Fatalf("doctor calls=%q err=%v journal=%q", ran, err, out)
			}
		})
	}
}

func TestAutomaticUpgradeFailureJournal(t *testing.T) {
	tests := []struct {
		name, private, want string
		inject              func(*autoUpdateDeps, func(), string)
	}{
		{"signature", "https://example.invalid/private-signature", "release signature pre-check failed (error_class=permission)", func(deps *autoUpdateDeps, called func(), private string) {
			deps.inspect = func(releaseTarget) error {
				called()
				return &url.Error{Op: "Get", URL: private, Err: syscall.EACCES}
			}
		}},
		{"discovery", "https://example.invalid/private-discovery", "resolve latest release (error_class=permission)", func(deps *autoUpdateDeps, called func(), private string) {
			deps.resolve = func() (autoLatestRelease, error) {
				called()
				return autoLatestRelease{Target: releaseTarget{tag: private}}, &url.Error{Op: "Get", URL: private, Err: syscall.EACCES}
			}
		}},
		{"systemctl", "/private/systemd/unit.service", "automatic-upgrade health preflight failed (error_class=permission)", func(deps *autoUpdateDeps, called func(), private string) {
			deps.systemctl = func(...string) (string, error) {
				called()
				return "", &os.PathError{Op: "systemctl", Path: private, Err: syscall.EACCES}
			}
			deps.preflight = func() error {
				return automaticUpgradePreflight(deps.paths.systemdDir, func() ([]string, error) {
					_, err := deps.systemctl("list-units")
					return nil, err
				})
			}
		}},
		{"persist", "/private/upgrade/state.json", "persist automatic-update outcome (error_class=disk_full)", func(deps *autoUpdateDeps, called func(), private string) {
			deps.writeState = func(string, autoUpdateState, updatepolicy.RootScope) error {
				called()
				return &os.PathError{Op: "write", Path: private, Err: syscall.ENOSPC}
			}
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			deps, _, now := automaticTestDeps(t)
			targets, _, err := scanRootAutoServiceTargets(deps)
			if err != nil || len(targets) != 1 {
				t.Fatalf("targets=%v err=%v", targets, err)
			}
			writeTargetDesired(t, targets[0], updatepolicy.Desired{Enabled: true, DelaySeconds: 1, Generation: 1, UpdatedAt: now.Unix()})
			oldProvider, oldUID, oldExit := autoUpdateDepsProvider, effectiveUID, commandExit
			t.Cleanup(func() { autoUpdateDepsProvider, effectiveUID, commandExit = oldProvider, oldUID, oldExit })
			called, code := 0, 0
			tc.inject(&deps, func() { called++ }, tc.private)
			autoUpdateDepsProvider = func() autoUpdateDeps { return deps }
			effectiveUID = func() int { return 0 }
			commandExit = func(status int) { code = status }
			out := captureUpgradeJournal(t, func() { cmdUpgradeAuto([]string{"run"}) })
			if called == 0 || code != 1 || strings.Contains(out, tc.private) || !strings.Contains(out, tc.want) {
				t.Fatalf("calls=%d exit=%d journal=%q", called, code, out)
			}
		})
	}
}

func TestAutomaticUpgradeFailureJournalHealthConfig(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "candidate")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	const unit = "anvil-private-fixture"
	private := filepath.Join(dir, "private-config.toml")
	unitFile := "[Service]\nExecStart=/opt/anvil/anvil -config " + private + "\n"
	if err := os.WriteFile(filepath.Join(dir, unit+".service"), []byte(unitFile), 0600); err != nil {
		t.Fatal(err)
	}
	var applied upgradeApplyResult
	var applyErr error
	calls := 0
	out := captureUpgradeJournal(t, func() {
		applyErr = applyVerifiedUpgrade(binary, upgradeApplyOptions{
			current: "v3.7.0", target: "v3.7.1", automatic: true, systemdDir: dir, result: &applied,
			runningServices: func() ([]string, error) {
				calls++
				return []string{unit}, nil
			},
		})
	})
	if applyErr == nil || applied.installBegan || calls != 1 || strings.Contains(out, private) ||
		strings.Contains(out, unit) || !strings.Contains(out, "service not checked") || !strings.Contains(out, "error_class=not_found") {
		t.Fatalf("calls=%d result=%+v err=%v journal=%q", calls, applied, applyErr, out)
	}
}
