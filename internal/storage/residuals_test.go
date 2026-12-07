package storage

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
)

// Two nodes on one disk each pass the cap check alone; together their caps
// may not pass what the disk can hold.
func TestCheckCapsAddsNodesOnOneDisk(t *testing.T) {
	root := t.TempDir()
	node := func(name string, maxBytes int64, enabled bool) Options {
		return Options{
			Dir: filepath.Join(root, name, DirName), Enabled: enabled, MaxBytes: maxBytes,
			FreeBytes: func(string) (int64, error) { return 10 * testGiB, nil },
		}
	}
	if err := CheckCaps([]Options{node("a", 6*testGiB, true), node("b", 6*testGiB, true)}); err == nil ||
		!strings.Contains(err.Error(), "2 nodes on one disk") {
		t.Fatalf("6 GiB + 6 GiB on a 10 GiB disk = %v, want a refusal", err)
	}
	if err := CheckCaps([]Options{node("a", 4*testGiB, true), node("b", 6*testGiB, true)}); err != nil {
		t.Fatalf("4 GiB + 6 GiB on a 10 GiB disk = %v, want ok", err)
	}
	if err := CheckCaps([]Options{node("a", 6*testGiB, true), node("b", 600*testGiB, false)}); err != nil {
		t.Fatalf("a node with storage off counts nothing: %v", err)
	}
}

// A settings write that does not touch storage succeeds while the storage
// check would fail; one that touches the cap is refused with a reason.
func TestSettingsWriteCheckLeavesUnrelatedKeysAlone(t *testing.T) {
	cfg := &config.Config{}
	cfg.Node.DataDir = t.TempDir()
	cfg.Node.PublicURL = "https://node.invalid"
	cfg.Storage.Enabled = true
	cfg.Storage.MaxBytes = 1 << 49 // 512 TiB
	if err := SettingsWriteCheck([]string{"api.rate_limit"}, cfg); err != nil {
		t.Fatalf("unrelated key refused: %v", err)
	}
	err := SettingsWriteCheck([]string{"storage.max_bytes"}, cfg)
	if err == nil {
		t.Fatal("cap over the disk accepted")
	}
	if !errors.Is(err, ErrCapOverDisk) {
		t.Fatalf("refusal %v is not ErrCapOverDisk", err)
	}
}

// A cap over the disk does not stop the store from opening: uploads are
// refused by the cap and the floor, and the status reports it.
func TestOpenWithCapOverDiskStillBoots(t *testing.T) {
	store, _ := newTestStore(t, func(o *Options) {
		o.MaxBytes = 1 << 49
		o.FreeBytes = func(string) (int64, error) { return 6 * testGiB, nil }
	})
	status := store.Status()
	if !status.CapExceedsDisk() {
		t.Fatalf("status %+v does not report the cap over the disk", status)
	}
	if _, err := store.Reserve(1<<20, 60, time.Minute); err != nil {
		t.Fatalf("a small upload above the floor was refused: %v", err)
	}
	if err := store.CheckFits(10*testGiB, 60); err == nil {
		t.Fatal("a file beyond the free space was accepted")
	}
}

// Boot removes content with no record and upload temps, and never touches a
// file that has a record.
func TestOpenKeepsRecordedContentAndRemovesRecordless(t *testing.T) {
	clock := &testClock{now: time.Unix(1_800_000_000, 0)}
	opts := testOptions(filepath.Join(t.TempDir(), DirName), clock)
	store, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	obj := putBytes(t, store, []byte("kept content"), "02aa")
	objects := filepath.Join(opts.Dir, objectsDirName)
	orphan := filepath.Join(objects, "recordless-content")
	temp := filepath.Join(objects, ".upload-left")
	for _, p := range []string{orphan, temp} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if _, err := os.Stat(filepath.Join(objects, obj.Hash)); err != nil {
		t.Fatalf("recorded content was removed: %v", err)
	}
	for _, p := range []string{orphan, temp} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s survived boot: %v", filepath.Base(p), err)
		}
	}
	if st := reopened.Status(); st.FileCount != 1 || st.Used != int64(len("kept content")) {
		t.Fatalf("status after boot = %+v", st)
	}
}

func TestParseBytesRefusesLessThanOneByte(t *testing.T) {
	for _, text := range []string{"0.5", "0.4B", "0.0001K"} {
		if _, err := ParseBytes(text); err == nil {
			t.Errorf("ParseBytes(%q) accepted a size under one byte", text)
		}
	}
	if got, err := ParseBytes("1"); err != nil || got != 1 {
		t.Errorf("ParseBytes(1) = %d, %v", got, err)
	}
}
