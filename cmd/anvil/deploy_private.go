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
	if err := os.MkdirAll(filepath.Dir(dataDir), 0755); err != nil {
		return err
	}
	for _, path := range []string{dataDir, dir} {
		if err := os.Mkdir(path, 0700); err != nil && !os.IsExist(err) {
			return fmt.Errorf("create %s: %w", path, err)
		}
	}
	return nil
}
