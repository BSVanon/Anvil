//go:build unix

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

func ensurePrivatePublishDirectory(path string, syncParent func(string) error) error {
	path = filepath.Clean(path)
	missing := make([]string, 0, 2)
	for ancestor := path; ; ancestor = filepath.Dir(ancestor) {
		_, err := os.Lstat(ancestor)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("inspect publish directory %s: %w", ancestor, err)
		}
		missing = append(missing, ancestor)
		if parent := filepath.Dir(ancestor); parent == ancestor {
			return fmt.Errorf("create publish directory %s: no existing ancestor", path)
		}
	}
	for i := len(missing) - 1; i >= 0; i-- {
		dir := missing[i]
		if err := os.Mkdir(dir, 0700); err != nil {
			return fmt.Errorf("create publish directory %s: %w", dir, err)
		}
		parent := filepath.Dir(dir)
		if err := syncParent(parent); err != nil {
			return fmt.Errorf("sync parent directory %s after creating publish directory %s: %w", parent, dir, err)
		}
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
