//go:build linux || darwin

package updatepolicy

import (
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
	raw, err := scope.ReadDaemonFile(dataDir, "settings.toml", os.Geteuid(), 64)
	if err != nil || string(raw) != "value" {
		t.Fatalf("raw=%q err=%v", raw, err)
	}
}
