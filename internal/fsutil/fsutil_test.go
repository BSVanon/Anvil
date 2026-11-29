package fsutil

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSyncDir(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		if err := SyncDir(t.TempDir()); err != nil {
			t.Fatalf("SyncDir: %v", err)
		}
	})

	t.Run("missing path", func(t *testing.T) {
		if err := SyncDir(filepath.Join(t.TempDir(), "missing")); err == nil {
			t.Fatal("SyncDir returned nil for missing path")
		}
	})

	t.Run("file path", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		_ = SyncDir(path)
	})
}
