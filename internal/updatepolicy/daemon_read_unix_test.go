//go:build linux || darwin

package updatepolicy

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestReadDaemonFileReadsRegularEntry(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(root, "data")
	if err := os.Mkdir(dataDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "settings.toml"), []byte("value"), 0640); err != nil {
		t.Fatal(err)
	}
	scope := RootScope{Path: root, UID: os.Geteuid()}
	raw, err := scope.ReadDaemonFile(dataDir, "settings.toml", os.Geteuid(), os.Getegid(), 64)
	if err != nil || string(raw) != "value" {
		t.Fatalf("raw=%q err=%v", raw, err)
	}
}

func TestReadDaemonFileRequiresDaemonReadPermission(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	if err := os.Mkdir(dataDir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dataDir, "settings.toml")
	if err := os.WriteFile(path, []byte("private"), 0000); err != nil {
		t.Fatal(err)
	}
	scope := RootScope{Path: root, UID: os.Geteuid()}
	if raw, err := scope.ReadDaemonFile(dataDir, "settings.toml", os.Geteuid(), os.Getegid(), 64); !errors.Is(err, ErrUnsafeDataDirectory) || raw != nil {
		t.Fatalf("raw=%q err=%v", raw, err)
	}
}
