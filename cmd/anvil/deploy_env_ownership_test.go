//go:build linux || darwin

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDeployStopsWhenEnvOwnershipChangeFails(t *testing.T) {
	plan, configDir := testDeployPlan(t)
	stubDeployOwnership(t, nil)
	binDir := t.TempDir()
	chown := filepath.Join(binDir, "chown")
	if err := os.WriteFile(chown, []byte("#!/bin/sh\nexit 37\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)
	envFile := filepath.Join(configDir, "node-a.env")
	code, stderr := runDeployStep(t, func() { preflightDeployPlans([]deployPlan{plan}, configDir, false) })
	if code != 1 || strings.TrimSpace(stderr) != "FATAL: set env file ownership: "+envFile {
		t.Errorf("exit=%d stderr=%q", code, stderr)
	}
	if _, err := os.Lstat(envFile); !os.IsNotExist(err) {
		t.Errorf("failed deploy left an env file that a retry would skip: %v", err)
	}
}
