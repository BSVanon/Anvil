//go:build linux || darwin || freebsd

package main

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestUpgradeLockModeUnderUmask(t *testing.T) {
	for _, tc := range []struct {
		name string
		mask int
	}{{"077", 0077}, {"000", 0000}} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "upgrade.lock")
			old := syscall.Umask(tc.mask)
			defer syscall.Umask(old)
			unlock, acquired, err := acquireUpgradeLock(path)
			if err != nil || !acquired {
				t.Fatalf("acquire = %v, %v", acquired, err)
			}
			defer unlock()
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Mode().Perm(); got != 0644 {
				t.Errorf("lock mode = %04o, want 0644", got)
			}
		})
	}
}
