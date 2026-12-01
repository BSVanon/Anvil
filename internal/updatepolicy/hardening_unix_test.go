//go:build linux || darwin

package updatepolicy

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestReviewTempCleanupLeavesDaemonOwnedReservedName(t *testing.T) {
	root := secureTestRoot(t)
	name := ".updates-0123456789abcdef0123456789abcdef"
	path := filepath.Join(root, name)
	if err := unix.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	dir, err := os.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	cleanupDesiredTemps(dir)
	if info, err := os.Lstat(path); err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		t.Fatalf("daemon entry=%v err=%v", info, err)
	}
}
