package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
)

func TestWireContentServeCreatesOnlyDataDirFolder(t *testing.T) {
	dataDir := t.TempDir()
	cfg := &config.Config{}
	cfg.Node.DataDir = dataDir
	cfg.Content.TxFolder = filepath.Join(dataDir, "transactions")
	ensureContentFolder(cfg, quietLogger)
	if info, err := os.Stat(cfg.Content.TxFolder); err != nil || !info.IsDir() {
		t.Fatalf("configured folder = %v, %v", info, err)
	}

	cfg.Content.TxFolder = filepath.Join(t.TempDir(), "outside")
	ensureContentFolder(cfg, quietLogger)
	if _, err := os.Stat(cfg.Content.TxFolder); !os.IsNotExist(err) {
		t.Fatalf("outside folder was created: %v", err)
	}
}
