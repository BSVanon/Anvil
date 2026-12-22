package main

import (
	"fmt"
	"os"
	"path/filepath"
)

// createPrivateDir makes dir, and the data directory above it, with mode
// 0700. The data directory's own parents stay 0755 so the node's account can
// still reach it. A directory that already exists keeps its mode: the daemon
// tightens its own directories at start and doctor --yes fixes the rest.
func createPrivateDir(dataDir, dir string) error {
	if err := makeDeployDir(filepath.Dir(dataDir), 0755); err != nil {
		return err
	}
	for _, path := range []string{dataDir, dir} {
		if err := makeDeployDir(path, 0700); err != nil {
			return fmt.Errorf("create %s: %w", path, err)
		}
	}
	return nil
}

// checkDeployDir is the read-only preflight used by a dry run.
func checkDeployDir(path string) error {
	parent := filepath.Dir(path)
	if parent != path && parent != "." {
		if err := checkDeployDir(parent); err != nil {
			return err
		}
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s: deploy directory is a symlink", path)
	}
	if !info.IsDir() {
		return fmt.Errorf("%s: deploy path is not a directory", path)
	}
	return nil
}
