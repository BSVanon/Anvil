package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/diagnostics"
)

func TestAutomaticUpgradeEntryJournal(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "private-node.toml")
	unit := "anvil-private.service"
	writeUnitFile(t, dir, unit, fmt.Sprintf("[Service]\nExecStart=/opt/anvil/anvil -config %s\n", missing))
	oldDir, oldExit := cliSystemdDir, commandExit
	t.Cleanup(func() { cliSystemdDir, commandExit = oldDir, oldExit })
	cliSystemdDir = dir
	code := 0
	commandExit = func(status int) { code = status }
	out := captureUpgradeJournal(t, func() { dispatch([]string{"upgrade", "auto", "run"}) })
	for _, want := range []string{"network setup failed", "node configuration referenced by systemd", "error_class=not_found"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %q", want, out)
		}
	}
	if code != 1 || strings.Contains(out, missing) || strings.Contains(out, unit) {
		t.Fatalf("exit=%d journal=%q", code, out)
	}
}

func TestUpgradeDoctorInheritedPipeDrainBound(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "doctor")
	// The descendant still owns both pipes when the repair exits.
	const script = "#!/bin/sh\nsleep 4 &\nexit 0\n"
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err := captureUpgradeDoctor(binary, "--yes", 10*time.Second)
	if elapsed := time.Since(start); err != nil || elapsed < 900*time.Millisecond || elapsed > 3*time.Second {
		t.Fatalf("repair returned %v after %v, want successful exit bounded by WaitDelay", err, elapsed)
	}
}

func TestAutomaticUpgradeOrphanAndMigrationJournal(t *testing.T) {
	for _, automatic := range []bool{false, true} {
		t.Run(fmt.Sprint(automatic), func(t *testing.T) {
			kills, completions := 0, 0
			out := captureUpgradeJournal(t, func() {
				cleanUpgradeOrphans([]diagnostics.AnvilProcess{{PID: 42, CmdLine: "anvil /private/orphan"}}, func(proc diagnostics.AnvilProcess) error {
					kills++
					return &os.PathError{Op: "kill", Path: "/private/kill", Err: syscall.EACCES}
				}, automatic)
				err := runUpgradeMigration(exec.Command("sh", "-c", "echo /private/migration-out; echo /private/migration-err >&2; exit 7"), automatic, func() { completions++ })
				var exit *exec.ExitError
				if !errors.As(err, &exit) || exit.ExitCode() != 7 {
					t.Errorf("migration error = %v", err)
				}
			})
			if kills != 1 || completions != 1 || !strings.Contains(out, "killing orphan anvil PID 42") {
				t.Fatalf("kills=%d completions=%d output=%q", kills, completions, out)
			}
			for _, value := range []string{"/private/orphan", "/private/kill", "/private/migration-out", "/private/migration-err"} {
				if strings.Contains(out, value) == automatic {
					t.Errorf("unexpected visibility for %q in %q", value, out)
				}
			}
			if automatic && (!strings.Contains(out, "error_class=permission") || !strings.Contains(out, "overlay-migrate failed (exit_code=7)")) {
				t.Fatalf("journal = %q", out)
			}
		})
	}
}

func TestAutomaticUpgradeUnitRewriteJournal(t *testing.T) {
	for _, tc := range []struct {
		name, source, want string
		rewrite            func(string, bool) int
	}{
		{"doctor-hook", "", "replace systemd unit; check permissions and storage (error_class=permission)", ensureExecStartPreHookInWithDiagnostics},
		{"gateway-replace", gatewayCapabilityInsertAnchor, "replace systemd unit; check permissions and storage (error_class=permission)", ensureGatewayCapabilitiesInWithDiagnostics},
		{"gateway-anchor", "", "gateway unit unchanged; expected exactly one", ensureGatewayCapabilitiesInWithDiagnostics},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			unit := "anvil-private.service"
			source := "[Service]\nExecStart=/opt/anvil/anvil\n" + tc.source + "\n"
			writeUnitFile(t, dir, unit, source)
			if tc.name != "gateway-anchor" {
				if os.Geteuid() == 0 {
					t.Skip("root can write to the read-only fixture directory")
				}
				if err := os.Chmod(dir, 0500); err != nil {
					t.Fatal(err)
				}
				defer os.Chmod(dir, 0700)
			}
			out := captureUpgradeJournal(t, func() {
				if got := tc.rewrite(dir, true); got != 0 {
					t.Errorf("rewrote %d unit files", got)
				}
			})
			if !strings.Contains(out, tc.want) || strings.Contains(out, unit) || strings.Contains(out, dir) {
				t.Fatalf("journal = %q, want %q", out, tc.want)
			}
			assertFileContents(t, filepath.Join(dir, unit), source)
		})
	}
}

func TestAutomaticRollbackVersionMismatchJournal(t *testing.T) {
	for _, version := range []string{"previous", "private-status-body"} {
		t.Run(version, func(t *testing.T) {
			destination, backup := writeUpgradeBinaryPair(t)
			control := &recordedUpgradeControl{}
			calls := 0
			deps := control.deps(func(endpoint, expected string) error {
				calls++
				client := &http.Client{Transport: upgradeHealthRoundTripper(func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(fmt.Sprintf("{%q:%q}", "version", version)))}, nil
				})}
				return probeUpgradeStatusWithClient(client, endpoint, expected)
			})
			unit := "anvil-private.service"
			err := restartServicesWithHealth(upgradeRestartPlan{
				services: []string{unit}, endpoints: map[string]string{unit: "http://private.invalid/status"},
				destination: destination, backup: backup, backupAvailable: true, automatic: true,
				targetVersion: "private-target", previousVersion: "previous",
			}, deps)
			if err == nil || calls != 2 {
				t.Fatalf("calls=%d rollback error=%v", calls, err)
			}
			got := automaticInstallFailureMessage(err)
			wantCount, outcome := 1, "previous binary restored and services healthy"
			if version != "previous" {
				wantCount, outcome = 2, "previous binary restored but its services also failed checks"
			}
			if strings.Count(got, "version mismatch") != wantCount || !strings.Contains(got, outcome) || strings.Contains(got, "private") {
				t.Fatalf("journal = %q", got)
			}
			assertFileContents(t, destination, "old binary")
		})
	}
}
