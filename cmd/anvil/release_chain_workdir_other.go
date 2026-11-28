//go:build !unix

package main

import (
	"fmt"
	"os"
)

func ensurePrivatePublishDirectory(path string, _ func(string) error) error {
	if err := os.MkdirAll(path, 0700); err != nil {
		return fmt.Errorf("create publish directory %s: %w", path, err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("inspect publish directory %s: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("publish directory %s is not a real directory", path)
	}
	// Non-Unix systems skip Unix effective-owner and group/other mode checks.
	return nil
}
