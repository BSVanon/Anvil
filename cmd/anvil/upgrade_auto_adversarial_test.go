package main

import (
	"errors"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/release"
	"github.com/BSVanon/Anvil/internal/updatepolicy"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func TestPostInstallStateWriteFailureNeedsAttentionAndKeepsMarker(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	writes := 0
	deps.writeState = func(path string, state autoUpdateState, scope updatepolicy.RootScope) error {
		writes++
		if writes == 2 {
			return &os.PathError{Op: "write", Path: path, Err: syscall.EROFS}
		}
		return writeAutoUpdateState(path, state, scope)
	}
	deps.upgrade = func(_ releaseTarget, _ bool, before func() error, _ func(func() error) error, _ func(string)) (upgradeApplyResult, error) {
		if err := before(); err != nil {
			return upgradeApplyResult{}, err
		}
		return upgradeApplyResult{installBegan: true}, errors.New("partial install requires repair")
	}

	got := runAutomaticUpdate(defaultAutoUpdateDelay, deps)
	if got.Result != "needs_attention" || !strings.Contains(got.Message, "persist automatic-update outcome (error_class=read_only)") || strings.Contains(got.Message, deps.paths.statePath) {
		t.Fatalf("post-install state failure = %+v", got)
	}
	state, err := readAutoUpdateState(deps.paths.statePath)
	if err != nil || state.Installing == nil || state.Installing.Release != "v3.7.1" {
		t.Fatalf("durable marker = %+v, err=%v", state.Installing, err)
	}
}

func TestTerminalWriteFailureNeedsAttentionForEveryPostApplyOutcome(t *testing.T) {
	for _, test := range []struct {
		name string
		run  func() (upgradeApplyResult, error)
	}{
		{name: "success", run: func() (upgradeApplyResult, error) { return upgradeApplyResult{}, nil }},
		{name: "clean rollback", run: func() (upgradeApplyResult, error) {
			return upgradeApplyResult{installBegan: true}, &cleanRollbackError{message: "rolled back cleanly"}
		}},
		{name: "failure", run: func() (upgradeApplyResult, error) {
			return upgradeApplyResult{installBegan: true}, errors.New("repair required")
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			deps, _, _ := automaticTestDeps(t)
			writes := 0
			deps.writeState = func(path string, state autoUpdateState, scope updatepolicy.RootScope) error {
				writes++
				if writes == 2 {
					return &os.PathError{Op: "write", Path: path, Err: syscall.ENOSPC}
				}
				return writeAutoUpdateState(path, state, scope)
			}
			deps.upgrade = func(_ releaseTarget, _ bool, before func() error, _ func(func() error) error, _ func(string)) (upgradeApplyResult, error) {
				if err := before(); err != nil {
					return upgradeApplyResult{}, err
				}
				return test.run()
			}
			got := runAutomaticUpdate(defaultAutoUpdateDelay, deps)
			if got.Result != "needs_attention" || !strings.Contains(got.Message, "persist automatic-update outcome (error_class=disk_full)") || strings.Contains(got.Message, deps.paths.statePath) {
				t.Fatalf("outcome=%+v", got)
			}
			state, err := readAutoUpdateState(deps.paths.statePath)
			if err != nil || state.Installing == nil {
				t.Fatalf("marker=%+v err=%v", state.Installing, err)
			}
		})
	}
}

func TestInstallingMarkerWriteFailurePreventsMutation(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	deps.writeState = func(string, autoUpdateState, updatepolicy.RootScope) error { return errors.New("disk full") }
	mutated := false
	deps.upgrade = func(_ releaseTarget, _ bool, before func() error, _ func(func() error) error, _ func(string)) (upgradeApplyResult, error) {
		if err := before(); err != nil {
			return upgradeApplyResult{}, err
		}
		mutated = true
		return upgradeApplyResult{}, nil
	}
	got := runAutomaticUpdate(defaultAutoUpdateDelay, deps)
	if got.Result != "failed" || mutated {
		t.Fatalf("outcome=%+v mutated=%v", got, mutated)
	}
}

func TestBusyRunDoesNotReadOrWriteState(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	if err := os.Remove(deps.paths.statePath); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(deps.paths.statePath, 0755); err != nil {
		t.Fatal(err)
	}
	deps.lock = func(string) (func(), bool, error) { return func() {}, false, nil }
	writes := 0
	deps.writeState = func(string, autoUpdateState, updatepolicy.RootScope) error { writes++; return nil }
	got := runAutomaticUpdate(defaultAutoUpdateDelay, deps)
	if got.Result != "busy" || writes != 0 {
		t.Fatalf("outcome=%+v writes=%d", got, writes)
	}
}

func TestInterruptedMutationBoundariesLeaveMarkerForNextRun(t *testing.T) {
	boundaries := []string{
		"binary_installed", "service_stop:anvil-a", "exec_start_pre_units_rewritten",
		"gateway_units_rewritten", "migration_completed:anvil-a", "service_start:anvil-a",
		"rollback_service_stop:anvil-a", "rollback_binary_restored", "backup_removed", "doctor_completed",
	}
	installerSource, err := os.ReadFile("upgrade_auto_install.go")
	if err != nil {
		t.Fatal(err)
	}
	healthSource, err := os.ReadFile("upgrade_health.go")
	if err != nil {
		t.Fatal(err)
	}
	allSource := string(installerSource) + string(healthSource)
	for _, boundary := range boundaries {
		literal := strings.Split(boundary, ":")[0]
		if !strings.Contains(allSource, `"`+literal) {
			t.Fatalf("installer does not expose mutation boundary %q", boundary)
		}
		t.Run(strings.ReplaceAll(boundary, ":", "_"), func(t *testing.T) {
			deps, _, _ := automaticTestDeps(t)
			deps.mutationBoundary = func(got string) {
				if got == boundary {
					panic("simulated process death")
				}
			}
			deps.upgrade = func(_ releaseTarget, _ bool, before func() error, _ func(func() error) error, stop func(string)) (upgradeApplyResult, error) {
				if err := before(); err != nil {
					return upgradeApplyResult{}, err
				}
				stop(boundary)
				return upgradeApplyResult{}, nil
			}
			func() {
				defer func() { _ = recover() }()
				_ = runAutomaticUpdate(defaultAutoUpdateDelay, deps)
			}()
			deps.mutationBoundary = nil
			deps.upgrade = func(releaseTarget, bool, func() error, func(func() error) error, func(string)) (upgradeApplyResult, error) {
				t.Fatal("next run reached installer")
				return upgradeApplyResult{}, nil
			}
			got := runAutomaticUpdate(defaultAutoUpdateDelay, deps)
			if got.Result != "needs_attention" || !strings.Contains(got.Message, "anvil doctor") {
				t.Fatalf("next outcome=%+v", got)
			}
		})
	}
}

func TestUncheckableRunningServiceIsNotHealthy(t *testing.T) {
	starts := 0
	err := restartServicesWithHealth(upgradeRestartPlan{
		services: []string{"anvil-a"}, endpoints: map[string]string{}, targetVersion: "v3.7.1",
	}, upgradeHealthDeps{
		probe: func(string, string) error { return nil },
		service: upgradeServiceControl{
			start: func(string) error { starts++; return nil },
			stop:  func(string) error { return nil },
		},
		clock: upgradeClock{now: time.Now, sleep: func(time.Duration) {}},
	})
	if err == nil || !strings.Contains(err.Error(), "not checked") {
		t.Fatalf("uncheckable service accepted after %d start(s): %v", starts, err)
	}
}

func TestReleaseSignatureIsBoundToExactTag(t *testing.T) {
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	checksums := []byte("0123456789abcdef\n")
	sig, err := release.Sign("v3.7.1", checksums, key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := release.VerifyWithKeys("v3.7.2", checksums, sig, []*ec.PublicKey{key.PubKey()}); err == nil {
		t.Fatal("signature for a different tag was accepted")
	}
}

func TestVersionOverflowReturnsError(t *testing.T) {
	huge := strings.Repeat("9", 100)
	for _, tag := range []string{"v" + huge + ".0.0", "v3." + huge + ".1", "v3.7." + huge} {
		if _, err := semverCompare(tag, "v3.7.0"); err == nil {
			t.Fatalf("overflowing version %q compared without error", tag)
		}
	}
	comparison, err := semverCompare("v03.007.001", "3.7.0")
	if err != nil || comparison <= 0 {
		t.Fatalf("leading-zero comparison=%d err=%v", comparison, err)
	}
}
