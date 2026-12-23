package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

// queryFailureDeps is a box with two recognized nodes and one helper unit,
// each with a valid, enabled desired state on the nodes.
func queryFailureDeps(t *testing.T) (autoUpdateDeps, *fakeSystemd) {
	t.Helper()
	deps, _, now := automaticTestDeps(t)
	addAutoTestUnit(t, deps.paths.systemdDir, "anvil-b", filepath.Join(filepath.Dir(deps.paths.systemdDir), "data-b"))
	helper := "[Unit]\nDescription=helper\n[Service]\nExecStart=/usr/bin/true\n"
	if err := os.WriteFile(filepath.Join(deps.paths.systemdDir, "anvil-helper.service"), []byte(helper), 0644); err != nil {
		t.Fatal(err)
	}
	fake := newFakeSystemd(deps.paths.systemdDir)
	deps.unitInfo = fake.unitInfo
	targets, _, err := scanRootAutoServiceTargets(deps)
	if err != nil || len(targets) != 2 {
		t.Fatalf("targets=%+v err=%v", targets, err)
	}
	for index, target := range targets {
		writeTargetDesired(t, target, updatepolicy.Desired{Enabled: true, Generation: uint64(index + 1), UpdatedAt: now.Unix() - 1})
	}
	return deps, fake
}

// A hard systemctl show failure on one unit is that unit's refusal, with a
// fixed reason, and never drops the other nodes from the candidates.
func TestHardQueryFailureOnHelperUnitKeepsOtherCandidates(t *testing.T) {
	deps, fake := queryFailureDeps(t)
	fake.failing["anvil-helper.service"] = true

	targets, reasons, err := scanRootAutoServiceTargets(deps)
	if err != nil || len(targets) != 2 || reasons["anvil-helper"] != updatepolicy.ReasonUnitUnrecognized {
		t.Fatalf("targets=%+v reasons=%v err=%v", targets, reasons, err)
	}
	candidates, policyReasons := readAutomaticPolicies(deps)
	if len(candidates) != 2 || policyReasons["anvil-a"] != updatepolicy.ReasonValid || policyReasons["anvil-b"] != updatepolicy.ReasonValid {
		t.Fatalf("candidates=%+v reasons=%v", candidates, policyReasons)
	}
	judgments, err := judgeNodeUnits(deps)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, judgment := range judgments {
		if judgment.Service != "anvil-helper" {
			if judgment.Reason != "" {
				t.Fatalf("healthy node refused: %+v", judgment)
			}
			continue
		}
		found = true
		if judgment.Reason != updatepolicy.UnitReasonUnitQueryFailed || !updatepolicy.IsUnitRecognitionReason(judgment.Reason) {
			t.Fatalf("helper judgment=%+v", judgment)
		}
	}
	if !found {
		t.Fatalf("no judgment names the failing unit: %+v", judgments)
	}
	check := doctorAutomaticUpdateReport(deps)[1]
	if check.Healthy || !strings.Contains(check.Message, "anvil-helper (unit_unrecognized: "+nodeReasonMessage(updatepolicy.UnitReasonUnitQueryFailed)+")") {
		t.Fatalf("doctor desired check=%+v", check)
	}
	if strings.Contains(check.Message, "anvil-a") || strings.Contains(check.Message, "anvil-b") {
		t.Fatalf("healthy nodes named: %q", check.Message)
	}
	if !strings.Contains(nodeReasonMessage(updatepolicy.UnitReasonUnitQueryFailed), "systemd could not report") {
		t.Fatalf("reason message=%q", nodeReasonMessage(updatepolicy.UnitReasonUnitQueryFailed))
	}
}

// A node unit systemd cannot report blocks automatic install for the whole
// box: its stored policy (an off, say) is unknown and the binary is shared.
// The failing unit and every other unit are still reported by reason.
func TestHardQueryFailureOnNodeUnitBlocksInstallAndNamesTheUnit(t *testing.T) {
	deps, fake := queryFailureDeps(t)
	fake.failing["anvil-b.service"] = true

	if targets, _, err := scanRootAutoServiceTargets(deps); err == nil || len(targets) != 0 {
		t.Fatalf("scan targets=%+v err=%v", targets, err)
	}
	judgments, err := judgeNodeUnits(deps)
	if !errors.Is(err, errNodeUnitQuery) {
		t.Fatalf("err=%v", err)
	}
	reasonOf := map[string]string{}
	for _, judgment := range judgments {
		reasonOf[judgment.Service] = judgment.Reason
	}
	if reasonOf["anvil-b"] != updatepolicy.UnitReasonUnitQueryFailed || reasonOf["anvil-a"] != "" || reasonOf["anvil-helper"] != "" {
		t.Fatalf("reasons=%v", reasonOf)
	}
	candidates, reasons := readAutomaticPolicies(deps)
	if len(candidates) != 0 || reasons["anvil-b"] != updatepolicy.ReasonUnitUnrecognized || reasons["anvil-a"] != updatepolicy.ReasonValid {
		t.Fatalf("candidates=%+v reasons=%v", candidates, reasons)
	}
	committed := false
	if err := commitAutomaticUpgrade(deps, func() error { committed = true; return nil }); err == nil || committed {
		t.Fatalf("install committed with a node unit unreported: err=%v committed=%v", err, committed)
	}
	check := doctorAutomaticUpdateReport(deps)[1]
	if check.Healthy || !strings.Contains(check.Message, "anvil-b (unit_unrecognized: "+nodeReasonMessage(updatepolicy.UnitReasonUnitQueryFailed)+")") {
		t.Fatalf("doctor desired check=%+v", check)
	}
	installed := false
	deps.upgrade = func(_ releaseTarget, _ bool, before func() error, commit func(func() error) error, _ func(string)) (upgradeApplyResult, error) {
		installed = true
		return upgradeApplyResult{}, before()
	}
	if result := automaticPolicyRun(nil, deps); installed || result.Result == "installed" {
		t.Fatalf("result=%+v installed=%v", result, installed)
	}
}

// A failure that systemd's output cannot be parsed (too large, invalid) is
// contained the same way.
func TestUnparsableQueryOutputIsContainedToItsUnit(t *testing.T) {
	deps, _ := queryFailureDeps(t)
	real := deps.unitInfo
	deps.unitInfo = func(name string) (effectiveUnit, error) {
		if name == "anvil-helper.service" {
			return effectiveUnit{}, errUnitQueryInvalid
		}
		return real(name)
	}
	targets, reasons, err := scanRootAutoServiceTargets(deps)
	if err != nil || len(targets) != 2 || reasons["anvil-helper"] != updatepolicy.ReasonUnitUnrecognized {
		t.Fatalf("targets=%+v reasons=%v err=%v", targets, reasons, err)
	}
}

// An unreadable managed directory still stops the whole scan: there is no
// unit to contain the failure to.
func TestUnreadableUnitDirectoryStillFailsTheScan(t *testing.T) {
	deps, _ := queryFailureDeps(t)
	deps.paths.systemdDir = filepath.Join(deps.scope.Path, "missing")
	if _, _, err := scanRootAutoServiceTargets(deps); err == nil {
		t.Fatalf("err=%v", err)
	}
}
