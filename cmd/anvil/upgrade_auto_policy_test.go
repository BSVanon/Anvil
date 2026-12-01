package main

import (
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

func TestAutomaticPolicySelectionNewestTieAndInvalidMix(t *testing.T) {
	t.Run("newest wins", func(t *testing.T) {
		deps, _, now := automaticTestDeps(t)
		addAutoTestUnit(t, deps.paths.systemdDir, "anvil-b", filepath.Join(filepath.Dir(deps.paths.systemdDir), "data-b"))
		targets, _, err := scanRootAutoServiceTargets(deps)
		if err != nil || len(targets) != 2 {
			t.Fatalf("targets=%v err=%v", targets, err)
		}
		writeTargetDesired(t, targets[0], updatepolicy.Desired{Enabled: false, DelaySeconds: 1, Generation: 1, UpdatedAt: now.Unix() - 1})
		writeTargetDesired(t, targets[1], updatepolicy.Desired{Enabled: true, DelaySeconds: 2, Generation: 2, UpdatedAt: now.Unix()})
		got, ok := effectiveAutomaticPolicyFromTargets(targets, deps)
		if !ok || got.Target.Service != "anvil-b" || got.Desired.DelaySeconds != 2 {
			t.Fatalf("effective=%+v ok=%v", got, ok)
		}
	})
	t.Run("timestamp ties use service name", func(t *testing.T) {
		deps, _, now := automaticTestDeps(t)
		addAutoTestUnit(t, deps.paths.systemdDir, "anvil-b", filepath.Join(filepath.Dir(deps.paths.systemdDir), "data-b"))
		targets, _, _ := scanRootAutoServiceTargets(deps)
		for index, target := range targets {
			writeTargetDesired(t, target, updatepolicy.Desired{Enabled: index == 0, DelaySeconds: int64(index + 1), Generation: uint64(index + 1), UpdatedAt: now.Unix()})
		}
		got, ok := effectiveAutomaticPolicyFromTargets(targets, deps)
		if !ok || got.Target.Service != "anvil-a" {
			t.Fatalf("effective=%+v ok=%v", got, ok)
		}
	})
	t.Run("invalid and valid uses valid", func(t *testing.T) {
		deps, _, now := automaticTestDeps(t)
		dataB := filepath.Join(filepath.Dir(deps.paths.systemdDir), "data-b")
		addAutoTestUnit(t, deps.paths.systemdDir, "anvil-b", dataB)
		targets, _, _ := scanRootAutoServiceTargets(deps)
		writeTargetDesired(t, targets[0], updatepolicy.Desired{Enabled: true, DelaySeconds: 5, Generation: 1, UpdatedAt: now.Unix()})
		if err := os.WriteFile(filepath.Join(dataB, updatepolicy.DesiredFileName), []byte(`{"sentinel":"not echoed"}`), 0600); err != nil {
			t.Fatal(err)
		}
		candidates, reasons := readAutomaticPolicies(deps)
		got, ok := effectiveAutomaticPolicy(candidates)
		if !ok || got.Target.Service != "anvil-a" || reasons["anvil-b"] != updatepolicy.ReasonInvalid {
			t.Fatalf("effective=%+v reasons=%v", got, reasons)
		}
	})
}

func TestAutomaticPolicyDisabledIsNoOpAndObserved(t *testing.T) {
	deps, _, now := automaticTestDeps(t)
	targets, _, _ := scanRootAutoServiceTargets(deps)
	writeTargetDesired(t, targets[0], updatepolicy.Desired{Enabled: false, DelaySeconds: 86400, Generation: 3, UpdatedAt: now.Unix()})
	resolved, installed := false, false
	deps.resolve = func() (autoLatestRelease, error) { resolved = true; return autoLatestRelease{}, nil }
	deps.upgrade = func(releaseTarget, bool, func() error, func(string)) (upgradeApplyResult, error) {
		installed = true
		return upgradeApplyResult{}, nil
	}
	result := automaticPolicyRun(nil, deps)
	observed, reason, err := deps.scope.ReadObserved(deps.paths.observedPath)
	if result.Result != "disabled" || resolved || installed || err != nil || reason != "" || observed.Outcome != "disabled" || observed.Effective.Generation != 3 {
		t.Fatalf("result=%+v resolved=%v installed=%v observed=%+v reason=%s err=%v", result, resolved, installed, observed, reason, err)
	}
}

func TestAutomaticPolicyBusyDoesNotWait(t *testing.T) {
	deps, _, now := automaticTestDeps(t)
	targets, _, _ := scanRootAutoServiceTargets(deps)
	writeTargetDesired(t, targets[0], updatepolicy.Desired{Enabled: true, DelaySeconds: 0, Generation: 2, UpdatedAt: now.Unix()})
	deps.lock = func(string) (func(), bool, error) { return func() {}, false, nil }
	result := automaticPolicyRun(nil, deps)
	observed, _, err := deps.scope.ReadObserved(deps.paths.observedPath)
	if err != nil || result.Result != "lock_busy" || observed.Outcome != "lock_busy" {
		t.Fatalf("result=%+v observed=%+v err=%v", result, observed, err)
	}
}

func addAutoTestUnit(t *testing.T, systemdDir, service, dataDir string) {
	t.Helper()
	account, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(filepath.Dir(systemdDir), service+".toml")
	unit := fmt.Sprintf("[Service]\nUser=%s\nReadWritePaths=%s\nExecStart=/opt/anvil/anvil -config %s\n", account.Username, dataDir, configPath)
	if err := os.WriteFile(filepath.Join(systemdDir, service+".service"), []byte(unit), 0644); err != nil {
		t.Fatal(err)
	}
}

func writeTargetDesired(t *testing.T, target autoServiceTarget, desired updatepolicy.Desired) {
	t.Helper()
	scope := updatepolicy.RootScope{Path: filepath.Dir(target.DataDir), UID: os.Geteuid()}
	if err := scope.WriteDesired(target.DataDir, desired, target.UID, target.GID, time.Unix(desired.UpdatedAt, 0).UTC()); err != nil {
		t.Fatal(err)
	}
}

func TestAutomaticPolicyOutcomeMapping(t *testing.T) {
	if got := observedOutcome(autoRunResult{Result: "waiting", EligibleAt: timePtr(time.Now())}); got != "waiting_delay" {
		t.Fatalf("outcome=%s", got)
	}
}

func timePtr(value time.Time) *time.Time { return &value }
