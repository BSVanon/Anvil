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
