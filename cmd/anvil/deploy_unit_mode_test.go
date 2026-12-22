package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDeployPreservesExistingUnitMode(t *testing.T) {
	for _, name := range []string{"regular", "symlink"} {
		t.Run(name, func(t *testing.T) {
			plan, configDir := testDeployPlan(t)
			stubDeployOwnership(t, nil)
			target := plan.unitPath
			if name == "symlink" {
				target = filepath.Join(filepath.Dir(plan.unitPath), "existing.service")
				if err := os.Symlink(target, plan.unitPath); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(target, []byte("old unit"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(target, 0600); err != nil {
				t.Fatal(err)
			}
			if code, stderr := runDeployStep(t, func() { deployResolvedPlan(plan, configDir, false) }); code != -1 {
				t.Fatalf("deploy exited %d: %s", code, stderr)
			}
			info, err := os.Stat(target)
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Mode().Perm(); got != 0600 {
				t.Errorf("unit mode = %04o, want 0600", got)
			}
			body, err := os.ReadFile(target)
			if err != nil || string(body) != plan.unitContent {
				t.Errorf("unit write differs from deploy plan: %v", err)
			}
		})
	}
}

func TestDeployWritesThroughDanglingUnitSymlink(t *testing.T) {
	plan, configDir := testDeployPlan(t)
	stubDeployOwnership(t, nil)
	target := filepath.Join(filepath.Dir(plan.unitPath), "missing.service")
	if err := os.Symlink(target, plan.unitPath); err != nil {
		t.Fatal(err)
	}
	if code, stderr := runDeployStep(t, func() { deployResolvedPlan(plan, configDir, false) }); code != -1 {
		t.Fatalf("deploy exited %d: %s", code, stderr)
	}
	body, err := os.ReadFile(target)
	if err != nil || string(body) != plan.unitContent {
		t.Fatalf("dangling unit link target not written: %v", err)
	}
}
