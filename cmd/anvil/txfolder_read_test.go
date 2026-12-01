//go:build !windows

package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/BSVanon/Anvil/internal/txsource"
)

func TestTxFolderCLIInputUsesOneOpenFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "input.tx")
	moved := filepath.Join(dir, "opened.tx")
	raw := cliTestTx(6)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	oldAfterStats := afterTxFolderInputStats
	afterTxFolderInputStats = func() error {
		if err := os.Rename(path, moved); err != nil {
			return err
		}
		return syscall.Mkfifo(path, 0o600)
	}
	t.Cleanup(func() { afterTxFolderInputStats = oldAfterStats })
	items, refusals, err := readTxFolderInputs([]string{path}, 1024)
	if err != nil || refusals != nil || len(items) != 1 || string(items[0].Raw) != string(raw) {
		t.Fatalf("read opened input = %#v, %#v, %v", items, refusals, err)
	}
}

func TestTxFolderCLIInputRefusesFIFOWithoutBlocking(t *testing.T) {
	path := filepath.Join(t.TempDir(), "input.fifo")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err := readTxFolderInputs([]string{path}, 1024)
	if err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("FIFO error = %v; want regular-file refusal", err)
	}
}

func TestTxFolderCLIInputGrowthUsesRealLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "input.tx")
	raw := cliTestTx(7)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	oldAfterStats := afterTxFolderInputStats
	afterTxFolderInputStats = func() error {
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			return err
		}
		if _, err := file.Write([]byte{0}); err != nil {
			_ = file.Close()
			return err
		}
		return file.Close()
	}
	t.Cleanup(func() { afterTxFolderInputStats = oldAfterStats })
	items, refusals, err := readTxFolderInputs([]string{path}, int64(len(raw)))
	if err != nil || items != nil || len(refusals) != 1 || refusals[0].Status != txsource.StatusTooLarge {
		t.Fatalf("grown input = %#v, %#v, %v; want too_large", items, refusals, err)
	}
}

func TestTxFolderCLIInputBatchStatCapUsesRealFiles(t *testing.T) {
	paths := []string{filepath.Join(t.TempDir(), "first"), filepath.Join(t.TempDir(), "second")}
	for _, path := range paths {
		file, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := file.Truncate(int64(txsource.BatchMaxBytes/2 + 1)); err != nil {
			_ = file.Close()
			t.Fatal(err)
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := readTxFolderInputs(paths, txsource.BatchMaxBytes); !errors.Is(err, txsource.ErrBatchTooLarge) {
		t.Fatalf("batch cap error = %v, want %v", err, txsource.ErrBatchTooLarge)
	}
}
