//go:build linux || darwin

package updatepolicy

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Only WriteRootFile's own temp names, regular files with one link owned by
// the scope's user and older than the cutoff, are removed.
func TestRemoveStaleRootTempsRemovesOnlyOldTempFiles(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	scope := RootScope{Path: root, UID: os.Geteuid()}
	dir := filepath.Join(root, "run", "anvil_doctor")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	old := now.Add(-2 * time.Hour)
	entry := func(name string, mtime time.Time) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatal(err)
		}
		return path
	}
	stale := entry(".status-0123456789abcdef0123456789abcdef", old)
	recent := entry(".status-fedcba9876543210fedcba9876543210", now.Add(-time.Minute))
	shortName := entry(".status-0123", old)
	otherPrefix := entry(".updates-0123456789abcdef0123456789abcdef", old)
	final := entry("0123456789abcdef.json", old)
	linked := entry(".status-11111111111111111111111111111111", old)
	if err := os.Link(linked, filepath.Join(dir, "second-link")); err != nil {
		t.Fatal(err)
	}
	symlink := filepath.Join(dir, ".status-22222222222222222222222222222222")
	if err := os.Symlink(final, symlink); err != nil {
		t.Fatal(err)
	}
	subdir := filepath.Join(dir, ".status-33333333333333333333333333333333")
	if err := os.Mkdir(subdir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := scope.RemoveStaleRootTemps(dir, time.Hour, now); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale temp still present: %v", err)
	}
	for _, path := range []string{recent, shortName, otherPrefix, final, linked, symlink, subdir} {
		if _, err := os.Lstat(path); err != nil {
			t.Fatalf("%s was removed: %v", filepath.Base(path), err)
		}
	}
	t.Run("another owner", func(t *testing.T) {
		other := entry(".status-44444444444444444444444444444444", old)
		foreign := RootScope{Path: root, UID: os.Geteuid() + 1}
		_ = foreign.RemoveStaleRootTemps(dir, time.Hour, now)
		if _, err := os.Lstat(other); err != nil {
			t.Fatalf("a scope of another user removed a file: %v", err)
		}
	})
	t.Run("missing directory", func(t *testing.T) {
		if err := scope.RemoveStaleRootTemps(filepath.Join(root, "run", "absent"), time.Hour, now); err != nil {
			t.Fatalf("missing directory: %v", err)
		}
	})
	t.Run("untrusted directory", func(t *testing.T) {
		if err := os.Chmod(dir, 0o777); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
		left := entry(".status-55555555555555555555555555555555", old)
		if err := scope.RemoveStaleRootTemps(dir, time.Hour, now); err == nil {
			t.Fatal("an other-writable directory was used")
		}
		if _, err := os.Lstat(left); err != nil {
			t.Fatalf("a file in an untrusted directory was removed: %v", err)
		}
	})
}
