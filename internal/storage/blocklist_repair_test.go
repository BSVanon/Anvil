package storage

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestCorruptBlocklistRefusesBlockAndUnblockUntilRepaired(t *testing.T) {
	s, _ := newTestStore(t, nil)
	opts := s.Options()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	before, after, extra := strings.Repeat("a1", 32), strings.Repeat("b2", 32), strings.Repeat("c3", 32)
	path := filepath.Join(opts.Dir, blocklistFileName)
	content := before + "\nnot-a-sha256\n" + after + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	broken, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = broken.Close() })
	if broken.BlocklistHealth() == nil {
		t.Fatal("corrupt blocklist did not set the boot load error")
	}
	for name, call := range map[string]func() error{
		"block new":     func() error { return broken.BlockHash(extra) },
		"block before":  func() error { return broken.BlockHash(before) },
		"unblock after": func() error { return broken.UnblockHash(after) },
		"unblock new":   func() error { return broken.UnblockHash(extra) },
	} {
		err := call()
		if !errors.Is(err, ErrBlocklistRepair) || errors.Is(err, ErrInvalidHash) {
			t.Fatalf("%s while the load error is set = %v, want ErrBlocklistRepair", name, err)
		}
	}
	if !strings.Contains(ErrBlocklistRepair.Error(), "fix or remove the file and restart") {
		t.Fatalf("the refusal does not name the repair: %v", ErrBlocklistRepair)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != content {
		t.Fatalf("a refused change rewrote the blocklist file: %q err=%v", got, err)
	}
	if err := broken.BlockHash("short"); !errors.Is(err, ErrInvalidHash) {
		t.Fatalf("a malformed hash = %v, want ErrInvalidHash", err)
	}
}

func TestBlocklistWriteFailureIsNotAnInvalidHash(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("needs a directory the process cannot write")
	}
	s, _ := newTestStore(t, nil)
	if err := os.Chmod(s.Options().Dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(s.Options().Dir, 0o700) })
	hash := strings.Repeat("d4", 32)
	err := s.BlockHash(hash)
	if err == nil || errors.Is(err, ErrInvalidHash) || errors.Is(err, ErrBlocklistRepair) {
		t.Fatalf("a write failure = %v, want a plain write error", err)
	}
	if s.IsHashBlocked(hash) {
		t.Fatal("a failed write left the hash blocked in memory")
	}
}
