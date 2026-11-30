package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestCmdDeployResolvesDataDirectoryBeforePreflight(t *testing.T) {
	t.Setenv("ANVIL_SET", "")
	root := t.TempDir()
	effectiveDir := filepath.Join(root, "effective-data")
	defaultBase := filepath.Join(root, "default-base")
	out := captureStdout(t, func() {
		cmdDeploy([]string{
			"--dry-run",
			"--config-dir", filepath.Join(root, "config"),
			"--data-dir", defaultBase,
			"--install-dir", filepath.Join(root, "install"),
			"--name", "node",
			"--public-url", "https://node.example.invalid",
			"--set", "node.data_dir=" + effectiveDir,
		})
	})
	if !strings.Contains(out, filepath.Join(effectiveDir, "headers")) {
		t.Fatalf("preflight did not use assigned data directory:\n%s", out)
	}
	if strings.Contains(out, filepath.Join(defaultBase, "anvil", "headers")) {
		t.Fatalf("preflight used the unassigned data directory:\n%s", out)
	}
}
