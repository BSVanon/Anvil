package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/updatepolicy"
	"golang.org/x/sys/unix"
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
	t.Run("timestamp ties prefer off, then service name", func(t *testing.T) {
		deps, _, now := automaticTestDeps(t)
		addAutoTestUnit(t, deps.paths.systemdDir, "anvil-b", filepath.Join(filepath.Dir(deps.paths.systemdDir), "data-b"))
		targets, _, _ := scanRootAutoServiceTargets(deps)
		for index, target := range targets {
			writeTargetDesired(t, target, updatepolicy.Desired{Enabled: index == 0, DelaySeconds: int64(index + 1), Generation: uint64(index + 1), UpdatedAt: now.Unix()})
		}
		got, ok := effectiveAutomaticPolicyFromTargets(targets, deps)
		if !ok || got.Target.Service != "anvil-b" || got.Desired.Enabled {
			t.Fatalf("effective=%+v ok=%v", got, ok)
		}
		for index, target := range targets {
			writeTargetDesired(t, target, updatepolicy.Desired{Enabled: true, DelaySeconds: int64(index + 1), Generation: uint64(index + 1), UpdatedAt: now.Unix()})
		}
		got, ok = effectiveAutomaticPolicyFromTargets(targets, deps)
		if !ok || got.Target.Service != "anvil-a" {
			t.Fatalf("same-value tie effective=%+v ok=%v", got, ok)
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

func TestAutomaticPolicyOffCommittedThroughDesiredLockBeforeRenameStopsRun(t *testing.T) {
	deps, _, now := automaticTestDeps(t)
	targets, _, err := scanRootAutoServiceTargets(deps)
	if err != nil || len(targets) != 1 {
		t.Fatalf("targets=%+v err=%v", targets, err)
	}
	writeTargetDesired(t, targets[0], updatepolicy.Desired{Enabled: true, DelaySeconds: 0, Generation: 1, UpdatedAt: now.Unix() - 1})
	replaced := false
	deps.upgrade = func(_ releaseTarget, _ bool, beforeReplace func() error, commit func(func() error) error, _ func(string)) (upgradeApplyResult, error) {
		if err := beforeReplace(); err != nil {
			return upgradeApplyResult{}, err
		}
		off := false
		if _, err := updatepolicy.UpdateDesired(targets[0].DataDir, &off, nil, *now); err != nil {
			return upgradeApplyResult{}, err
		}
		return upgradeApplyResult{}, commit(func() error {
			replaced = true
			return nil
		})
	}
	result := automaticPolicyRun(nil, deps)
	observed, reason, err := deps.scope.ReadObserved(deps.paths.observedPath)
	if err != nil || reason != "" || result.Result != "disabled" || replaced || observed.Outcome != "disabled" || observed.Effective.Enabled {
		t.Fatalf("result=%+v replaced=%v observed=%+v reason=%q err=%v", result, replaced, observed, reason, err)
	}
}

func TestAutomaticUpgradeOffBeforeRenameKeepsOldBinaryAfterStaging(t *testing.T) {
	deps, _, now := automaticTestDeps(t)
	targets, _, err := scanRootAutoServiceTargets(deps)
	if err != nil || len(targets) != 1 {
		t.Fatalf("targets=%+v err=%v", targets, err)
	}
	writeTargetDesired(t, targets[0], updatepolicy.Desired{Enabled: true, DelaySeconds: 0, Generation: 1, UpdatedAt: now.Unix() - 1})
	if candidates, _ := readAutomaticPolicies(deps); len(candidates) != 1 || !candidates[0].Desired.Enabled {
		t.Fatalf("earlier policy read=%+v", candidates)
	}
	installDir := filepath.Join(deps.scope.Path, "install")
	if err := os.MkdirAll(installDir, 0755); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(installDir, "anvil")
	if err := os.WriteFile(destination, []byte("old binary"), 0755); err != nil {
		t.Fatal(err)
	}
	verified := filepath.Join(deps.scope.Path, "verified-anvil")
	if err := os.WriteFile(verified, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	commitInstall := func(rename func() error) error {
		assertFileContents(t, destination+".bak", "old binary")
		staged, err := filepath.Glob(filepath.Join(installDir, ".anvil-stage-*"))
		if err != nil || len(staged) != 1 {
			t.Fatalf("staged=%v err=%v", staged, err)
		}
		off := false
		if _, err := updatepolicy.UpdateDesired(targets[0].DataDir, &off, nil, *now); err != nil {
			return err
		}
		return commitAutomaticUpgrade(deps, rename)
	}
	err = applyVerifiedUpgrade(verified, upgradeApplyOptions{
		current: "3.8.0", target: "v3.9.0", installDir: installDir,
		systemdDir: deps.paths.systemdDir, runningServices: func() ([]string, error) { return nil, nil },
		beforeInstall: func() error { return nil }, commitInstall: commitInstall,
	})
	if !errors.Is(err, errAutomaticPolicyDisabled) {
		t.Fatalf("upgrade error=%v", err)
	}
	assertFileContents(t, destination, "old binary")
}

func TestAutomaticPolicyPatchWaitsForBinaryRenameWhileRootHoldsDesiredLock(t *testing.T) {
	deps, _, now := automaticTestDeps(t)
	targets, _, err := scanRootAutoServiceTargets(deps)
	if err != nil || len(targets) != 1 {
		t.Fatalf("targets=%+v err=%v", targets, err)
	}
	writeTargetDesired(t, targets[0], updatepolicy.Desired{Enabled: true, DelaySeconds: 0, Generation: 1, UpdatedAt: now.Unix() - 1})
	patchStarted := make(chan struct{})
	patchDone := make(chan error, 1)
	renamed := make(chan struct{})
	oldHook := automaticPolicyLockedHook
	t.Cleanup(func() { automaticPolicyLockedHook = oldHook })
	automaticPolicyLockedHook = func() {
		go func() {
			close(patchStarted)
			off := false
			_, err := updatepolicy.UpdateDesired(targets[0].DataDir, &off, nil, *now)
			patchDone <- err
		}()
		<-patchStarted
		dir, err := os.Open(targets[0].DataDir)
		if err != nil {
			t.Fatal(err)
		}
		defer dir.Close()
		if err := unix.Flock(int(dir.Fd()), unix.LOCK_EX|unix.LOCK_NB); err == nil {
			unix.Flock(int(dir.Fd()), unix.LOCK_UN)
			t.Fatal("root did not hold the daemon desired-state lock")
		}
	}
	deps.upgrade = func(_ releaseTarget, _ bool, beforeReplace func() error, commit func(func() error) error, _ func(string)) (upgradeApplyResult, error) {
		if err := beforeReplace(); err != nil {
			return upgradeApplyResult{}, err
		}
		return upgradeApplyResult{}, commit(func() error {
			select {
			case err := <-patchDone:
				t.Fatalf("PATCH returned before rename: %v", err)
			default:
			}
			close(renamed)
			return nil
		})
	}
	result := automaticPolicyRun(nil, deps)
	if err := <-patchDone; err != nil {
		t.Fatal(err)
	}
	select {
	case <-renamed:
	default:
		t.Fatal("binary was not renamed")
	}
	if result.Result != "installed" {
		t.Fatalf("result=%+v", result)
	}
}

func TestAutomaticPolicyUnsafeDesiredLockStopsBeforeRenameWithFixedResult(t *testing.T) {
	deps, _, now := automaticTestDeps(t)
	targets, _, err := scanRootAutoServiceTargets(deps)
	if err != nil || len(targets) != 1 {
		t.Fatalf("targets=%+v err=%v", targets, err)
	}
	writeTargetDesired(t, targets[0], updatepolicy.Desired{Enabled: true, DelaySeconds: 0, Generation: 1, UpdatedAt: now.Unix()})
	replaced := false
	deps.upgrade = func(_ releaseTarget, _ bool, beforeReplace func() error, commit func(func() error) error, _ func(string)) (upgradeApplyResult, error) {
		if err := beforeReplace(); err != nil {
			return upgradeApplyResult{}, err
		}
		if err := os.Chmod(targets[0].DataDir, 0777); err != nil {
			return upgradeApplyResult{}, err
		}
		t.Cleanup(func() { _ = os.Chmod(targets[0].DataDir, 0755) })
		return upgradeApplyResult{}, commit(func() error {
			replaced = true
			return nil
		})
	}
	result := automaticPolicyRun(nil, deps)
	if result.Result != "needs_attention" || result.Message != errAutomaticPolicyLock.Error() || replaced {
		t.Fatalf("result=%+v replaced=%v", result, replaced)
	}
}

func TestAutomaticPolicyDisabledIsNoOpAndObserved(t *testing.T) {
	deps, _, now := automaticTestDeps(t)
	targets, _, _ := scanRootAutoServiceTargets(deps)
	writeTargetDesired(t, targets[0], updatepolicy.Desired{Enabled: false, DelaySeconds: 86400, Generation: 3, UpdatedAt: now.Unix()})
	resolved, installed := false, false
	deps.resolve = func() (autoLatestRelease, error) { resolved = true; return autoLatestRelease{}, nil }
	deps.upgrade = func(releaseTarget, bool, func() error, func(func() error) error, func(string)) (upgradeApplyResult, error) {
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
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		t.Fatal(err)
	}
	node := strings.TrimPrefix(service, "anvil-")
	unit := renderUnit(node, filepath.Dir(systemdDir), dataDir, "/opt/anvil")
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
