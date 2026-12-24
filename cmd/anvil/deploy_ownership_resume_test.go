package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A deploy whose data directory ownership change fails after the node's
// config was written must walk again on the next run, and finish the install
// without rewriting the config.
func TestDeployWalksAgainAfterAnOwnershipChangeThatDidNotFinish(t *testing.T) {
	plan, configDir := testDeployPlan(t)
	saved := deployHost
	t.Cleanup(func() { deployHost = saved })
	var walked []string
	failFirst := true
	deployHost.chownRecursive = func(path, _ string) error {
		walked = append(walked, path)
		if failFirst {
			failFirst = false
			return errors.New("set data directory ownership: time limit reached")
		}
		return nil
	}
	tomlPath := filepath.Join(configDir, "node-a.toml")
	marker := ownershipPendingPath(configDir, "a")

	code, stderr := runDeployStep(t, func() { deployResolvedPlan(plan, configDir, false) })
	if code != 1 || !strings.Contains(stderr, "time limit reached") {
		t.Fatalf("first run: exit=%d stderr=%q", code, stderr)
	}
	if !fileExists(tomlPath) || !fileExists(marker) || deployPlanInstalled(plan, configDir) {
		t.Fatalf("first run left toml=%v marker=%v installed=%v", fileExists(tomlPath), fileExists(marker), deployPlanInstalled(plan, configDir))
	}
	if pending := pendingDeployPlans([]deployPlan{plan}, configDir); len(pending) != 1 {
		t.Fatalf("the unfinished node is not pending: %v", pending)
	}
	if err := os.WriteFile(tomlPath, []byte("# edited by the operator\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	code, stderr = runDeployStep(t, func() { deployResolvedPlan(plan, configDir, false) })
	if code != -1 {
		t.Fatalf("second run: exit=%d stderr=%q", code, stderr)
	}
	if len(walked) != 2 || walked[1] != plan.dataDir {
		t.Fatalf("the second run did not walk the data directory again: %v", walked)
	}
	if fileExists(marker) || !deployPlanInstalled(plan, configDir) {
		t.Fatal("the finished install kept its marker")
	}
	if kept, _ := os.ReadFile(tomlPath); string(kept) != "# edited by the operator\n" {
		t.Fatalf("the resumed run rewrote the config: %q", kept)
	}

	code, _ = runDeployStep(t, func() { deployResolvedPlan(plan, configDir, false) })
	if code != -1 || len(walked) != 2 {
		t.Fatalf("a finished install walked again: exit=%d walked=%v", code, walked)
	}
}

func TestDeployDryRunLeavesNoOwnershipMarker(t *testing.T) {
	plan, configDir := testDeployPlan(t)
	calls := stubDeployOwnership(t, nil)
	runDeployStep(t, func() { deployResolvedPlan(plan, configDir, true) })
	if fileExists(ownershipPendingPath(configDir, "a")) || len(*calls) != 0 {
		t.Fatalf("dry run left a marker or walked: %v", *calls)
	}
}

// A marker that cannot be written must stop the deploy before the unit and the
// config exist: a node with a config and no marker counts as installed and its
// data directory would never be walked. The marker's name is longer than the
// config's, so a node name at the file name limit fits the config alone.
func TestDeployWritesTheOwnershipMarkerBeforeTheConfig(t *testing.T) {
	plan, configDir := testDeployPlan(t)
	long := strings.Repeat("n", 240)
	plan.node = long
	calls := stubDeployOwnership(t, nil)
	tomlPath := filepath.Join(configDir, "node-"+long+".toml")

	code, stderr := runDeployStep(t, func() { deployResolvedPlan(plan, configDir, false) })
	if code != 1 || !strings.Contains(stderr, "write ownership marker") {
		t.Fatalf("exit=%d stderr=%q", code, stderr)
	}
	if fileExists(tomlPath) || fileExists(plan.unitPath) {
		t.Fatalf("the config or unit was written without a marker: toml=%v unit=%v", fileExists(tomlPath), fileExists(plan.unitPath))
	}
	if deployPlanInstalled(plan, configDir) || len(*calls) != 0 {
		t.Fatalf("the node counts as installed or was walked: %v", *calls)
	}
	if pending := pendingDeployPlans([]deployPlan{plan}, configDir); len(pending) != 1 {
		t.Fatalf("the unfinished node is not pending: %v", pending)
	}
}

// A death after the marker and before the config leaves a marker alone: the
// next run writes the unit and the config and walks the data directory.
func TestDeployRunsAgainFromAMarkerWithoutAConfig(t *testing.T) {
	plan, configDir := testDeployPlan(t)
	calls := stubDeployOwnership(t, nil)
	marker := ownershipPendingPath(configDir, "a")
	if err := os.WriteFile(marker, []byte("left by a run that died\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if deployPlanInstalled(plan, configDir) {
		t.Fatal("a marker alone counts as installed")
	}
	code, stderr := runDeployStep(t, func() { deployResolvedPlan(plan, configDir, false) })
	if code != -1 {
		t.Fatalf("exit=%d stderr=%q", code, stderr)
	}
	if !fileExists(filepath.Join(configDir, "node-a.toml")) || !fileExists(plan.unitPath) || len(*calls) != 1 || fileExists(marker) {
		t.Fatalf("the rerun did not finish: calls=%v marker=%v", *calls, fileExists(marker))
	}
}
