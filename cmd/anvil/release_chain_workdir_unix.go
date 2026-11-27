//go:build unix

package main

import (
	"fmt"
	"os"
	"syscall"
)

func ensurePrivatePublishDirectory(path string) error {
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
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Geteuid() {
		return fmt.Errorf("publish directory %s is not owned by the effective user", path)
	}
	if info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("publish directory %s is writable or accessible by group or others", path)
	}
	return nil
}
