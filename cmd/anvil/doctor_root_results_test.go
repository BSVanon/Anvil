//go:build unix

package main

import (
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/diagnostics"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

// healthyRootDoctorDeps is a box where every root-observed row is ok: the
// automatic-update fixture, an owner-only data directory, a config file with
// no secret, and probes that find nothing wrong. No root, systemd or /proc.
func healthyRootDoctorDeps(t *testing.T) (rootDoctorDeps, rootDoctorNode) {
	t.Helper()
	auto := healthyDoctorAutoDeps(t)
	targets, _, err := scanRootAutoServiceTargets(auto)
	if err != nil || len(targets) != 1 {
		t.Fatalf("targets=%v err=%v", targets, err)
	}
	target := targets[0]
	if err := os.Chmod(target.DataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target.ConfigPath, []byte("[node]\ndata_dir = \""+target.DataDir+"\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	deps := rootDoctorDeps{
		auto:           auto,
		scope:          auto.scope,
		observationDir: filepath.Join(auto.scope.Path, "run", "anvil_doctor"),
		findOrphans:    func() ([]diagnostics.AnvilProcess, error) { return nil, nil },
		services: func() ([]diagnostics.ServiceState, error) {
			return []diagnostics.ServiceState{{Name: "anvil-a", ActiveState: "active", SubState: "running", NRestarts: 40}}, nil
		},
		privateTmp:     func(string) bool { return false },
		serviceStatus:  func(string) string { return "active" },
		binaryVersion:  func() string { return "3.10.2" },
		runningVersion: func(string) string { return "3.10.2" },
		daemonUser: func(string) (*user.User, error) {
			return &user.User{Uid: strconv.Itoa(os.Geteuid()), Gid: strconv.Itoa(os.Getegid())}, nil
		},
		daemonGroup: func(string) (*user.Group, error) { return &user.Group{Gid: strconv.Itoa(os.Getegid())}, nil },
	}
	return deps, rootDoctorNode{Service: target.Service, ConfigPath: target.ConfigPath, DataDir: target.DataDir, APIURL: "http://127.0.0.1:9333"}
}

func rootRows(t *testing.T, deps rootDoctorDeps, node rootDoctorNode) map[string]doctor.Result {
	t.Helper()
	rows := make(map[string]doctor.Result)
	for _, result := range rootDoctorResults(deps, observeRootDoctorBox(deps), node) {
		if _, seen := rows[result.ID]; seen {
			t.Fatalf("%s appears twice", result.ID)
		}
		rows[result.ID] = result
	}
	return rows
}

func TestRootDoctorResultsCoverExactlyTheRootObservedRows(t *testing.T) {
	deps, node := healthyRootDoctorDeps(t)
	rows := rootRows(t, deps, node)
	for _, id := range doctor.RootObservedIDs() {
		if rows[id].Status != doctor.StatusOK {
			t.Errorf("%s = %+v, want ok on the healthy fixture", id, rows[id])
		}
	}
	if len(rows) != 12 {
		t.Fatalf("rows = %d, want 12: %v", len(rows), rows)
	}
	if _, ok := rows["automatic_update.remediation"]; ok {
		t.Fatal("remediation was produced")
	}
	for _, result := range rootDoctorResults(deps, observeRootDoctorBox(deps), node) {
		if _, ok := doctor.SanitizeResult(result); !ok {
			t.Fatalf("%s is not a manifest row", result.ID)
		}
		safe, _ := doctor.SanitizeResult(result)
		if safe.Code == doctor.CodeInvalidResult {
			t.Fatalf("%s breaks its field schema: %+v", result.ID, result)
		}
	}
}

// Each row, one failing fixture: the same probe the text doctor reads,
// reporting the problem.
func TestRootDoctorResultsReportEachFailingState(t *testing.T) {
	cases := []struct {
		id      string
		want    doctor.Status
		prepare func(t *testing.T, deps *rootDoctorDeps, node rootDoctorNode)
	}{
		{"automatic_update.units", doctor.StatusFail, func(t *testing.T, deps *rootDoctorDeps, _ rootDoctorNode) {
			removeFile(t, filepath.Join(deps.auto.paths.systemdDir, autoTimerName))
		}},
		{"automatic_update.observation", doctor.StatusFail, func(t *testing.T, deps *rootDoctorDeps, _ rootDoctorNode) {
			removeFile(t, deps.auto.paths.observedPath)
		}},
		{"automatic_update.generation", doctor.StatusFail, func(t *testing.T, deps *rootDoctorDeps, _ rootDoctorNode) {
			now := deps.auto.now()
			targets, _, _ := scanRootAutoServiceTargets(deps.auto)
			writeTargetDesired(t, targets[0], updatepolicy.Desired{Enabled: true, DelaySeconds: 86400, Generation: 4, UpdatedAt: now.Add(-3 * time.Hour).Unix()})
			observed := updatepolicy.Observed{
				CheckedAt: now.Unix(), Effective: updatepolicy.Effective{Enabled: true, DelaySeconds: 86400, Generation: 3, SourceService: "anvil-a"},
				PerService: map[string]string{"anvil-a": updatepolicy.ReasonValid}, Outcome: "up_to_date", RunningVersion: deps.auto.current, LatestVersion: deps.auto.current,
			}
			if err := deps.auto.scope.WriteObserved(deps.auto.paths.observedPath, observed); err != nil {
				t.Fatal(err)
			}
		}},
		{"automatic_update.node_agreement", doctor.StatusFail, func(t *testing.T, deps *rootDoctorDeps, _ rootDoctorNode) {
			addAutoTestUnit(t, deps.auto.paths.systemdDir, "anvil-b", filepath.Join(deps.auto.scope.Path, "data-b"))
			targets, _, _ := scanRootAutoServiceTargets(deps.auto)
			writeTargetDesired(t, targets[1], updatepolicy.Desired{DelaySeconds: 86400, Generation: 5, UpdatedAt: deps.auto.now().Unix() + 60})
		}},
		{"automatic_update.drop_ins", doctor.StatusWarn, func(t *testing.T, deps *rootDoctorDeps, _ rootDoctorNode) {
			dir := filepath.Join(deps.auto.paths.systemdDir, "anvil-a.service.d")
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "nice.conf"), []byte("[Service]\nNice=5\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		{"binary.version_match", doctor.StatusFail, func(_ *testing.T, deps *rootDoctorDeps, _ rootDoctorNode) {
			deps.binaryVersion = func() string { return "3.10.3" }
		}},
		{"process.orphan", doctor.StatusFail, func(_ *testing.T, deps *rootDoctorDeps, _ rootDoctorNode) {
			deps.findOrphans = func() ([]diagnostics.AnvilProcess, error) {
				return []diagnostics.AnvilProcess{{PID: 4242, CmdLine: "/opt/anvil/anvil -config /etc/anvil/node-a.toml"}}, nil
			}
		}},
		{"config.file_secret", doctor.StatusFail, func(t *testing.T, _ *rootDoctorDeps, node rootDoctorNode) {
			if err := os.WriteFile(node.ConfigPath, []byte("[identity]\nwif = \"KzSecretValue\"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(node.ConfigPath, 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		{"data_dir.private", doctor.StatusFail, func(t *testing.T, _ *rootDoctorDeps, node rootDoctorNode) {
			if err := os.Chmod(node.DataDir, 0o755); err != nil {
				t.Fatal(err)
			}
		}},
		{"systemd.service_active", doctor.StatusFail, func(_ *testing.T, deps *rootDoctorDeps, _ rootDoctorNode) {
			deps.serviceStatus = func(string) string { return "failed" }
		}},
		{"systemd.crash_loop", doctor.StatusFail, func(_ *testing.T, deps *rootDoctorDeps, _ rootDoctorNode) {
			deps.services = func() ([]diagnostics.ServiceState, error) {
				return []diagnostics.ServiceState{{Name: "anvil-a", ActiveState: "activating", SubState: "auto-restart", NRestarts: 9}}, nil
			}
		}},
		{"systemd.private_tmp", doctor.StatusFail, func(_ *testing.T, deps *rootDoctorDeps, _ rootDoctorNode) {
			deps.privateTmp = func(service string) bool { return service == "anvil-a" }
		}},
	}
	covered := make(map[string]bool)
	for _, tc := range cases {
		t.Run(tc.id, func(t *testing.T) {
			deps, node := healthyRootDoctorDeps(t)
			tc.prepare(t, &deps, node)
			if got := rootRows(t, deps, node)[tc.id]; got.Status != tc.want {
				t.Fatalf("%s = %+v, want %s", tc.id, got, tc.want)
			}
		})
		covered[tc.id] = true
	}
	for _, id := range doctor.RootObservedIDs() {
		if !covered[id] {
			t.Errorf("%s has no failing fixture", id)
		}
	}
}

func TestRootDoctorResultsReportProbesThatCannotAnswer(t *testing.T) {
	deps, node := healthyRootDoctorDeps(t)
	deps.findOrphans = func() ([]diagnostics.AnvilProcess, error) { return nil, errors.New("scan failed") }
	deps.services = func() ([]diagnostics.ServiceState, error) { return nil, errors.New("list failed") }
	deps.binaryVersion = func() string { return "" }
	deps.serviceStatus = func(string) string { return "activating" }
	deps.daemonUser = func(string) (*user.User, error) { return nil, errors.New("no account") }
	removeFile(t, node.ConfigPath)
	rows := rootRows(t, deps, node)
	for id, want := range map[string]doctor.Status{
		"process.orphan": doctor.StatusWarn, "systemd.crash_loop": doctor.StatusWarn,
		"binary.version_match": doctor.StatusSkipped, "systemd.service_active": doctor.StatusWarn,
		"data_dir.private": doctor.StatusSkipped, "config.file_secret": doctor.StatusSkipped,
	} {
		if rows[id].Status != want {
			t.Errorf("%s = %+v, want %s", id, rows[id], want)
		}
	}
}

// The shared helpers read a status exactly as the text doctor's lines do.
func TestRootDoctorStatusHelpersMatchTheTextDoctor(t *testing.T) {
	for status, want := range map[string]doctor.Status{
		"active": doctor.StatusOK, "inactive": doctor.StatusFail, "failed": doctor.StatusFail,
		"activating": doctor.StatusWarn, "": doctor.StatusWarn,
	} {
		if got := serviceActiveStatus(status); got != want {
			t.Errorf("serviceActiveStatus(%q) = %s, want %s", status, got, want)
		}
	}
	if binaryVersionStatus("", "3.10.2") != doctor.StatusSkipped || binaryVersionStatus("3.10.1", "3.10.2") != doctor.StatusFail ||
		binaryVersionStatus("3.10.2", "3.10.2") != doctor.StatusOK {
		t.Fatal("binary version status differs from the text doctor")
	}
	for report, want := range map[*dataDirReport]doctor.Status{
		{}:                       doctor.StatusOK,
		{RootForeign: true}:      doctor.StatusWarn,
		{Changed: []string{"x"}}: doctor.StatusFail,
		{Failed: []string{"x"}}:  doctor.StatusFail,
	} {
		if got := dataDirPrivacyStatus(*report); got != want {
			t.Errorf("dataDirPrivacyStatus(%+v) = %s, want %s", *report, got, want)
		}
	}
}

func removeFile(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
}
