package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

// writeDropIn writes one drop-in under the test root.
func writeDropIn(t *testing.T, root, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(root, dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
	return path
}

// daemonView is what the node's own API answers for its data directory.
func daemonView(t *testing.T, deps autoUpdateDeps, dataDir string) (updatepolicy.Status, error) {
	t.Helper()
	previous := autoUpdateDepsProvider
	autoUpdateDepsProvider = func() autoUpdateDeps { return deps }
	t.Cleanup(func() { autoUpdateDepsProvider = previous })
	admin := (&nodeRuntime{cfg: &config.Config{Node: config.NodeConfig{DataDir: dataDir}}}).adminConfig()
	statusValue, err := admin.UpgradeStatus()
	if err != nil {
		t.Fatal(err)
	}
	status, ok := statusValue.(updatepolicy.Status)
	if !ok {
		t.Fatalf("status=%+v", statusValue)
	}
	enabled := true
	_, patchErr := admin.UpgradePatch(&enabled, nil)
	return status, patchErr
}

func TestNodeWithOnlyPrivateTmpDropInIsRecognizedOnBothSides(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	root := deps.scope.Path
	deps = rootedSystemdDeps(t, deps)
	dropIn := writeDropIn(t, root, "etc/systemd/system/anvil-a.service.d", "private-tmp.conf", "[Service]\nPrivateTmp=true\n")
	judgments, err := judgeNodeUnits(deps)
	if err != nil || len(judgments) != 1 || judgments[0].Reason != "" || len(judgments[0].DropIns) != 1 || judgments[0].DropIns[0] != dropIn {
		t.Fatalf("root judgments=%+v err=%v", judgments, err)
	}
	dataDir := filepath.Join(root, "data")
	record, err := deps.scope.ReadUnitRecord(dataDir, os.Geteuid())
	if err != nil || record.Outcome != updatepolicy.UnitRecognized || len(record.Files) != 2 ||
		record.Files[0].Path != filepath.Join(deps.paths.systemdDir, "anvil-a.service") || record.Files[1].Path != dropIn {
		t.Fatalf("record=%+v err=%v", record, err)
	}
	info, err := os.Lstat(filepath.Join(dataDir, updatepolicy.UnitRecordFileName))
	if err != nil || info.Mode().Perm() != 0644 || !info.Mode().IsRegular() {
		t.Fatalf("record file=%v err=%v", info, err)
	}
	// Recognized: GET names only the missing policy, and PATCH writes it.
	status, patchErr := daemonView(t, deps, dataDir)
	if patchErr != nil || status.UnitReason != "" || status.DesiredReason != updatepolicy.ReasonMissing {
		t.Fatalf("daemon status=%+v patch=%v", status, patchErr)
	}
	if desired, reason, _ := deps.scope.ReadDesired(dataDir, os.Geteuid(), deps.now()); reason != updatepolicy.ReasonValid || !desired.Enabled {
		t.Fatalf("desired=%+v reason=%s", desired, reason)
	}
}

func TestNodeDropInChangingUserIsRefusedByRootAndReportedWithRootsReason(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	root := deps.scope.Path
	deps = rootedSystemdDeps(t, deps)
	writeDropIn(t, root, "run/systemd/system/anvil-a.service.d", "50-user.conf", "[Service]\nUser=nobody\n")
	targets, reasons, err := scanRootAutoServiceTargets(deps)
	if err != nil || len(targets) != 0 || reasons["anvil-a"] != updatepolicy.ReasonUnitUnrecognized {
		t.Fatalf("root targets=%+v reasons=%v err=%v", targets, reasons, err)
	}
	if _, err := enableAutomaticUpdates(defaultAutoUpdateDelay, deps); err == nil {
		t.Fatal("auto on accepted a node systemd runs as another user")
	}
	if check := doctorAutomaticUpdateReport(deps)[1]; check.Healthy || check.Message != "node desired state is missing, unsafe, invalid, or unrecognized: anvil-a (unit_unrecognized: "+nodeReasonMessage("User")+")" {
		t.Fatalf("doctor desired check=%+v", check)
	}
	status, patchErr := daemonView(t, deps, filepath.Join(root, "data"))
	if status.DesiredReason != updatepolicy.ReasonUnitUnrecognized || status.UnitReason != "User" {
		t.Fatalf("daemon status=%+v", status)
	}
	var unitErr *api.UpgradeUnitError
	if !errors.As(patchErr, &unitErr) || !errors.Is(patchErr, api.ErrUpgradeUnitUnrecognized) || unitErr.Reason != "User" {
		t.Fatalf("patch err=%v", patchErr)
	}
}

func TestDropInAddedAfterRootsCheckReportsUnitChanged(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	root := deps.scope.Path
	deps = rootedSystemdDeps(t, deps)
	if _, err := judgeNodeUnits(deps); err != nil {
		t.Fatal(err)
	}
	writeDropIn(t, root, "etc/systemd/system/anvil-a.service.d", "later.conf", "[Service]\nNice=5\n")
	status, patchErr := daemonView(t, deps, filepath.Join(root, "data"))
	if status.DesiredReason != updatepolicy.ReasonUnitChanged || status.Desired != nil {
		t.Fatalf("daemon status=%+v", status)
	}
	if !errors.Is(patchErr, api.ErrUpgradeUnitChanged) {
		t.Fatalf("patch err=%v", patchErr)
	}
	if _, err := os.Stat(filepath.Join(root, "data", updatepolicy.DesiredFileName)); !os.IsNotExist(err) {
		t.Fatalf("desired file written: %v", err)
	}
	// Root's next check sees the drop-in changes nothing relied on.
	if _, err := judgeNodeUnits(deps); err != nil {
		t.Fatal(err)
	}
	if _, refusal := daemonNodeTarget(deps, filepath.Join(root, "data")); refusal != nil {
		t.Fatalf("refusal after root's check=%+v", refusal)
	}
	// A changed fragment is a change too.
	unitPath := filepath.Join(deps.paths.systemdDir, "anvil-a.service")
	raw, err := os.ReadFile(unitPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unitPath, append(raw, "Nice=5\n"...), 0644); err != nil {
		t.Fatal(err)
	}
	if _, refusal := daemonNodeTarget(deps, filepath.Join(root, "data")); refusal == nil || refusal.code != updatepolicy.ReasonUnitChanged {
		t.Fatalf("refusal after fragment change=%+v", refusal)
	}
}

func TestMissingRecordReportsUnitUnchecked(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	status, patchErr := daemonView(t, deps, filepath.Join(deps.scope.Path, "data"))
	if status.DesiredReason != updatepolicy.ReasonUnitUnchecked || status.Desired != nil {
		t.Fatalf("daemon status=%+v", status)
	}
	if !errors.Is(patchErr, api.ErrUpgradeUnitUnchecked) {
		t.Fatalf("patch err=%v", patchErr)
	}
}

func TestDaemonNormalizesUnrecognizedRecordReason(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	root := deps.scope.Path
	deps = rootedSystemdDeps(t, deps)
	if _, err := judgeNodeUnits(deps); err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(root, "data")
	record, err := deps.scope.ReadUnitRecord(dataDir, os.Geteuid())
	if err != nil {
		t.Fatal(err)
	}
	record.Outcome, record.Reason = updatepolicy.UnitUnrecognized, "not_a_root_reason"
	raw, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, updatepolicy.UnitRecordFileName), raw, 0644); err != nil {
		t.Fatal(err)
	}
	status, patchErr := daemonView(t, deps, dataDir)
	if status.UnitReason != updatepolicy.UnitReasonUnrecognized {
		t.Fatalf("daemon status=%+v", status)
	}
	var unitErr *api.UpgradeUnitError
	if !errors.As(patchErr, &unitErr) || unitErr.Reason != updatepolicy.UnitReasonUnrecognized {
		t.Fatalf("patch err=%v", patchErr)
	}
}

func TestNodeJudgmentReasonsAreFixed(t *testing.T) {
	reasons := append([]string{
		nodeReasonUnitFile,
		nodeReasonUnitFileValues,
		nodeReasonFiles,
		nodeReasonRecheck,
	}, effectiveServiceProperties...)
	for _, reason := range reasons {
		if !updatepolicy.IsUnitRecognitionReason(reason) {
			t.Errorf("root can write a reason outside the fixed set: %q", reason)
		}
	}
}

func TestTypeWideVendorDropInWithUnchangedValuesIsAccepted(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	root := deps.scope.Path
	deps = rootedSystemdDeps(t, deps)
	// A type-wide drop-in applies to the scheduler service too, so one that
	// set User would be refused there; this one changes nothing relied on.
	dropIn := writeDropIn(t, root, "usr/lib/systemd/system/service.d", "10-vendor.conf",
		"[Service]\nProtectHome=yes\nLimitNOFILE=65536\n")
	judgments, err := judgeNodeUnits(deps)
	if err != nil || len(judgments) != 1 || judgments[0].Reason != "" || len(judgments[0].DropIns) != 1 || judgments[0].DropIns[0] != dropIn {
		t.Fatalf("root judgments=%+v err=%v", judgments, err)
	}
	if _, err := enableAutomaticUpdates(defaultAutoUpdateDelay, deps); err != nil {
		t.Fatalf("auto on: %v", err)
	}
	if healthy, err := automaticUnitsHealthy(deps); err != nil || !healthy {
		t.Fatalf("units healthy=%v err=%v", healthy, err)
	}
	status, patchErr := daemonView(t, deps, filepath.Join(root, "data"))
	if patchErr != nil || status.UnitReason != "" || status.Desired == nil || !status.Desired.Enabled {
		t.Fatalf("daemon status=%+v patch=%v", status, patchErr)
	}
}

// Root never reads the record: a record rewritten to say recognized, which
// matches the files and which the node's API therefore believes, does not
// make root accept a unit systemd runs differently.
func TestRootIgnoresRecordWhenJudging(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	root, dataDir := deps.scope.Path, filepath.Join(deps.scope.Path, "data")
	deps = rootedSystemdDeps(t, deps)
	judgments, err := judgeNodeUnits(deps)
	if err != nil || len(judgments) != 1 || judgments[0].Reason != "" {
		t.Fatalf("judgments=%+v err=%v", judgments, err)
	}
	writeDropIn(t, root, "etc/systemd/system/anvil-a.service.d", "50-user.conf", "[Service]\nUser=nobody\n")
	info, err := deps.unitInfo("anvil-a.service")
	if err != nil {
		t.Fatal(err)
	}
	fragment := filepath.Join(deps.paths.systemdDir, "anvil-a.service")
	files, dirs, ok := fingerprintNodeUnit(deps.paths.systemdDir, "anvil-a.service", fragment, strings.Fields(info.DropInPaths), os.Geteuid(), os.Getegid())
	forged := updatepolicy.UnitRecord{
		Version: updatepolicy.UnitRecordVersion, Service: "anvil-a", Outcome: updatepolicy.UnitRecognized,
		CheckedAt: deps.now().Unix(), Files: files, DropInDirs: dirs,
	}
	if !ok || deps.scope.WriteUnitRecord(dataDir, judgments[0].file.UID, forged) != nil {
		t.Fatalf("forged record not written: ok=%v", ok)
	}
	if _, refusal := daemonNodeTarget(deps, dataDir); refusal != nil {
		t.Fatalf("the node's API should believe the forged record: %+v", refusal)
	}
	targets, reasons, err := scanRootAutoServiceTargets(deps)
	if err != nil || len(targets) != 0 || reasons["anvil-a"] != updatepolicy.ReasonUnitUnrecognized {
		t.Fatalf("root targets=%+v reasons=%v err=%v", targets, reasons, err)
	}
	if _, refusal := daemonNodeTarget(deps, dataDir); refusal == nil || refusal.code != updatepolicy.ReasonUnitUnrecognized || refusal.reason != "User" {
		t.Fatalf("root's fresh judgment should replace the forged record: %+v", refusal)
	}
}

func TestTimerInstalledIsTheSameForRootAndNode(t *testing.T) {
	deps := healthyDoctorAutoDeps(t)
	dataDir := filepath.Join(deps.scope.Path, "data")
	wants := filepath.Join(deps.paths.systemdDir, "timers.target.wants")
	if err := os.MkdirAll(wants, 0755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(wants, autoTimerName)
	compare := func(want bool) {
		t.Helper()
		rootStatus, err := automaticRootUpdateStatus(deps)
		if err != nil {
			t.Fatal(err)
		}
		nodeDeps := deps
		nodeDeps.paths.nodeDataDir = dataDir
		nodeStatus, err := automaticUpdateStatus(nodeDeps)
		if err != nil {
			t.Fatal(err)
		}
		if rootStatus.TimerInstalled != want || nodeStatus.TimerInstalled != want {
			t.Fatalf("root=%v node=%v want %v", rootStatus.TimerInstalled, nodeStatus.TimerInstalled, want)
		}
	}
	compare(false)
	if err := os.Symlink("../"+autoTimerName, link); err != nil {
		t.Fatal(err)
	}
	compare(true)
	if err := os.WriteFile(filepath.Join(deps.paths.systemdDir, autoTimerName), []byte(renderAutoTimer()+"OnBootSec=1min\n"), 0644); err != nil {
		t.Fatal(err)
	}
	compare(false)
}

// The review's B1 sequence: v3.9 `auto on`, a rollback to v3.8 whose
// `auto off` removes both scheduler units, then the re-upgrade's doctor
// remediation. The operator's last choice, off, must win and be named.
func TestRollbackOffSurvivesReupgrade(t *testing.T) {
	deps, _, now := automaticTestDeps(t)
	deps.systemctl = enabledTimerSystemctl
	addAutoTestUnit(t, deps.paths.systemdDir, "anvil-b", filepath.Join(deps.scope.Path, "data-b"))
	if _, err := enableAutomaticUpdates(defaultAutoUpdateDelay, deps); err != nil {
		t.Fatal(err)
	}
	before, _ := readAutomaticPolicies(deps)
	if len(before) != 2 || !before[0].Desired.Enabled || !before[1].Desired.Enabled {
		t.Fatalf("after auto on=%+v", before)
	}
	for _, name := range []string{autoServiceName, autoTimerName} {
		if err := os.Remove(filepath.Join(deps.paths.systemdDir, name)); err != nil {
			t.Fatal(err)
		}
	}
	*now = now.Add(3600e9)
	checks := doctorAutomaticUpdateRemediation(deps)
	if len(checks) != 1 || !checks[0].Notice || checks[0].Message != recordedOffMessage {
		t.Fatalf("remediation checks=%+v", checks)
	}
	after, reasons := readAutomaticPolicies(deps)
	if len(after) != 2 || reasons["anvil-a"] != updatepolicy.ReasonValid || reasons["anvil-b"] != updatepolicy.ReasonValid {
		t.Fatalf("after remediation=%+v reasons=%v", after, reasons)
	}
	for index, candidate := range after {
		if candidate.Desired.Enabled || candidate.Desired.UpdatedAt <= before[index].Desired.UpdatedAt ||
			candidate.Desired.Generation <= before[index].Desired.Generation {
			t.Fatalf("%s desired=%+v before=%+v", candidate.Target.Service, candidate.Desired, before[index].Desired)
		}
	}
	if healthy, err := automaticUnitsHealthy(deps); err != nil || !healthy {
		t.Fatalf("units healthy=%v err=%v", healthy, err)
	}
	observed, reason, _ := deps.scope.ReadObserved(deps.paths.observedPath)
	if reason != "" || observed.Effective.Enabled {
		t.Fatalf("observed=%+v reason=%s", observed, reason)
	}
	// A second doctor run has nothing left to name.
	if checks := doctorAutomaticUpdateRemediation(deps); len(checks) != 0 {
		t.Fatalf("second remediation checks=%+v", checks)
	}
}
