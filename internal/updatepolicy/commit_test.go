//go:build linux

package updatepolicy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestRootWriteReportsFinalNameGivenSecondLinkAfterRename(t *testing.T) {
	root := secureTestRoot(t)
	atomicAfterRenameSyncHook = func(dir *os.File, name string) {
		if err := unix.Linkat(int(dir.Fd()), name, int(dir.Fd()), name+".second", 0); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { atomicAfterRenameSyncHook = nil })
	now := time.Now().UTC().Truncate(time.Second)
	err := (RootScope{Path: root, UID: os.Geteuid()}).WriteDesired(root, Desired{DelaySeconds: 1, Generation: 1, UpdatedAt: now.Unix()}, os.Geteuid(), os.Getegid(), now)
	if err == nil || !strings.Contains(err.Error(), "final file changed") {
		t.Fatalf("err=%v", err)
	}
}

// The test process stands in for root (rootUID) and another uid for the
// daemon (ownerUID), so the file is root-owned from the reader's view.
func TestDesiredReaderAcceptsRootWrittenFileOnlyAsRootWritesIt(t *testing.T) {
	dir := secureTestRoot(t)
	rootUID, ownerUID := os.Geteuid(), os.Geteuid()+1
	now := time.Now().UTC().Truncate(time.Second)
	raw, err := json.Marshal(Desired{Enabled: true, DelaySeconds: 60, Generation: 3, UpdatedAt: now.Unix()})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, DesiredFileName)
	read := func() string {
		t.Helper()
		handle, err := os.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer handle.Close()
		_, reason, _ := readDesiredAt(handle, ownerUID, rootUID, now)
		return reason
	}
	mustWriteMode(t, path, raw, 0644)
	if reason := read(); reason != ReasonValid {
		t.Fatalf("root-written 0644 file: reason=%s", reason)
	}
	for _, mode := range []os.FileMode{0600, 0640, 0664, 0666} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		if reason := read(); reason != ReasonUnsafe {
			t.Fatalf("root-owned mode %v: reason=%s", mode, reason)
		}
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(path, path+".second"); err != nil {
		t.Fatal(err)
	}
	if reason := read(); reason != ReasonUnsafe {
		t.Fatalf("root-owned file with a second link: reason=%s", reason)
	}
}
