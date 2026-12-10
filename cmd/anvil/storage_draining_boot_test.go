package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/storage"
)

func TestOpenStorageDisabledKeepsExistingUnexpiredFiles(t *testing.T) {
	dataDir := t.TempDir()
	cfg, err := config.Parse([]byte("[node]\ndata_dir = " + `"` + dataDir + `"` + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	opts := storage.OptionsFromConfig(cfg)
	opts.MaxBytes = 1 << 20
	seed, err := storage.Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	reservation, err := seed.Reserve(1, 60, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := seed.Put(reservation.ID, strings.NewReader("x"), storage.PutMeta{RetentionMinutes: 60}); err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	rt := &nodeRuntime{cfg: cfg}
	opened, _ := rt.openStorage()
	if opened == nil || opened.FileCount() != 1 {
		t.Fatalf("disabled storage = %#v, want open store with the paid file", opened)
	}
	for _, cleanup := range rt.cleanups {
		cleanup()
	}

	emptyDir := t.TempDir()
	cfg.Node.DataDir = emptyDir
	rt = &nodeRuntime{cfg: cfg}
	opened, _ = rt.openStorage()
	if opened != nil {
		t.Fatal("disabled storage without a directory opened a store")
	}
	if _, err := os.Stat(filepath.Join(emptyDir, storage.DirName)); !os.IsNotExist(err) {
		t.Fatalf("disabled storage created a directory: %v", err)
	}
}

func TestOpenStorageDisabledBootMatrix(t *testing.T) {
	dataDir := t.TempDir()
	cfg, err := config.Parse([]byte("[node]\ndata_dir = " + `"` + dataDir + `"` + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	if opened, _ := (&nodeRuntime{cfg: cfg}).openStorage(); opened != nil {
		t.Fatal("disabled storage opened without a storage directory")
	}
	if _, err := os.Stat(filepath.Join(dataDir, storage.DirName)); !os.IsNotExist(err) {
		t.Fatalf("disabled storage created directory: %v", err)
	}
	opts := storage.OptionsFromConfig(cfg)
	opts.MaxBytes = 1 << 20
	opts.Now = func() time.Time { return time.Now().Add(-2 * time.Hour) }
	opts.TakedownFailpoint = func(point string) error {
		if point == storage.TakedownAfterMarker {
			return errors.New("crash after takedown marker")
		}
		return nil
	}
	seed, err := storage.Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	reservation, err := seed.Reserve(1, 60, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := seed.Put(reservation.ID, strings.NewReader("x"), storage.PutMeta{RetentionMinutes: 60}); err != nil {
		t.Fatal(err)
	}
	second, err := seed.Reserve(1, 60, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	marked, err := seed.Put(second.ID, strings.NewReader("y"), storage.PutMeta{RetentionMinutes: 60})
	if err != nil {
		t.Fatal(err)
	}
	if err := seed.TakedownObject(context.Background(), nil, marked.ID); err == nil {
		t.Fatal("takedown marker did not stop at crash seam")
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	opened, _ := (&nodeRuntime{cfg: cfg}).openStorage()
	if opened != nil {
		_ = opened.Close()
		t.Fatal("expired-only storage remained open")
	}
	// Closing the expired-only safety-net probe must release LevelDB for a
	// later normal boot.
	reopened, err := storage.Open(storage.OptionsFromConfig(cfg))
	if err != nil {
		t.Fatalf("expired-only store was not closable/reopenable: %v", err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
}
