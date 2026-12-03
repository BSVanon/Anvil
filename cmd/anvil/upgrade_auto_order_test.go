package main

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

// T1: the drop-in directory names systemd reads, written out literally so
// a derivation bug is not mirrored by the fake systemd.
func TestUnitDropInDirNamesAreTheOnesSystemdReads(t *testing.T) {
	tests := map[string][]string{
		"anvil-a.service":     {"anvil-a.service.d", "anvil-.service.d", "service.d"},
		"anvil_upgrade.timer": {"anvil_upgrade.timer.d", "timer.d"},
		"foo-bar@x.service":   {"foo-bar@x.service.d", "foo-bar@.service.d", "foo-.service.d", "service.d"},
		"a-b-c.service":       {"a-b-c.service.d", "a-b-.service.d", "a-.service.d", "service.d"},
	}
	for unit, want := range tests {
		if got := unitDropInDirNames(unit); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %v want %v", unit, got, want)
		}
	}
}

// Deploy installs or confirms the scheduler units before it writes any
// policy, so a failed install leaves no policy behind to be misread later.
func TestDeployInstallsUnitsBeforeWritingPolicy(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	dataDir := filepath.Join(deps.scope.Path, "data")
	plans := []deployPlan{{dataDir: dataDir, unitPath: filepath.Join(deps.paths.systemdDir, "anvil-a.service")}}
	failingEnable := func(args ...string) (string, error) {
		if len(args) > 0 && args[0] == "enable" {
			return "", errors.New("enable failed")
		}
		return enabledTimerSystemctl(args...)
	}
	deps.systemctl = failingEnable
	if err := configureDeployAutomaticUpdatesWith(deps, plans, true); err == nil {
		t.Fatal("deploy succeeded with a failed unit install")
	}
	if _, err := os.Stat(filepath.Join(dataDir, updatepolicy.DesiredFileName)); !os.IsNotExist(err) {
		t.Fatalf("policy written before the units were installed: %v", err)
	}
	deps.systemctl = enabledTimerSystemctl
	if err := configureDeployAutomaticUpdatesWith(deps, plans, true); err != nil {
		t.Fatal(err)
	}
	if healthy, err := automaticUnitsHealthy(deps); err != nil || !healthy {
		t.Fatalf("units healthy=%v err=%v", healthy, err)
	}
	if desired := onlyDesiredPolicy(t, deps); !desired.Enabled {
		t.Fatalf("desired=%+v", desired)
	}
	// An off choice is still recorded when the units are refused, as
	// `auto off` does, so a running scheduler cannot act on the earlier on.
	deps.systemctl = failingEnable
	if err := configureDeployAutomaticUpdatesWith(deps, plans, false); err == nil {
		t.Fatal("deploy succeeded with a failed unit install")
	}
	if desired := onlyDesiredPolicy(t, deps); desired.Enabled {
		t.Fatalf("desired after refused off=%+v", desired)
	}
}

func TestFreshDeployInstallsSchedulerAndRecordsOffPolicy(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	dataDir := filepath.Join(deps.scope.Path, "data")
	plans := []deployPlan{{dataDir: dataDir, unitPath: filepath.Join(deps.paths.systemdDir, "anvil-a.service")}}
	deps.systemctl = enabledTimerSystemctl
	if err := configureDeployAutomaticUpdatesWith(deps, plans, false); err != nil {
		t.Fatal(err)
	}
	if healthy, err := automaticUnitsHealthy(deps); err != nil || !healthy {
		t.Fatalf("units healthy=%v err=%v", healthy, err)
	}
	if desired := onlyDesiredPolicy(t, deps); desired.Enabled {
		t.Fatalf("fresh deploy desired=%+v", desired)
	}
	if judgments, err := judgeNodeUnits(deps); err != nil || len(judgments) != 1 || judgments[0].Reason != "" {
		t.Fatalf("judgments=%+v err=%v", judgments, err)
	}
	if _, err := enableAutomaticUpdates(defaultAutoUpdateDelay, deps); err != nil {
		t.Fatalf("auto on: %v", err)
	}
	previous := autoUpdateDepsProvider
	autoUpdateDepsProvider = func() autoUpdateDeps { return deps }
	t.Cleanup(func() { autoUpdateDepsProvider = previous })
	runtime := &nodeRuntime{cfg: &config.Config{Node: config.NodeConfig{DataDir: dataDir}}}
	enabled := false
	if _, err := runtime.adminConfig().UpgradePatch(&enabled, nil); err != nil {
		t.Fatalf("PATCH /admin/upgrade: %v", err)
	}
}

// T2: with a valid policy dated 0 there is no strictly older valid time,
// so migration copies the policy rather than date a node off at a tie.
func TestOlderThanValidHasNoRoomBelowZero(t *testing.T) {
	at := func(updatedAt int64) []autoPolicyCandidate {
		return []autoPolicyCandidate{{Desired: updatepolicy.Desired{UpdatedAt: updatedAt}}}
	}
	if value, ok := olderThanValid(at(0)); ok {
		t.Fatalf("older than 0 = %d", value)
	}
	if value, ok := olderThanValid(at(10)); !ok || value != 9 {
		t.Fatalf("older than 10 = %d ok=%v", value, ok)
	}
}
