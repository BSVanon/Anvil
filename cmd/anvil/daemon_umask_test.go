//go:build unix

package main

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const umaskHelperEnv = "ANVIL_TEST_UMASK_HELPER_DIR"

// TestDaemonUmaskHelperProcess is the body of the child process the tests
// below start; run directly it does nothing. The umask is set in the child,
// so the test process's own umask is never touched.
func TestDaemonUmaskHelperProcess(t *testing.T) {
	dir := os.Getenv(umaskHelperEnv)
	if dir == "" {
		t.Skip("child process body")
	}
	previous := applyDaemonUmask()
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte("x"), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "previous"), []byte{byte(previous)}, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestApplyDaemonUmaskMakesNewFilesAndDirsPrivate(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestDaemonUmaskHelperProcess$")
	cmd.Env = append(environmentWithout(umaskHelperEnv), umaskHelperEnv+"="+dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child: %v\n%s", err, out)
	}
	file, err := os.Stat(filepath.Join(dir, "file"))
	if err != nil {
		t.Fatal(err)
	}
	if file.Mode().Perm()&0o077 != 0 {
		t.Errorf("a file created with 0666 is %04o, want no group or other bits", file.Mode().Perm())
	}
	sub, err := os.Stat(filepath.Join(dir, "sub"))
	if err != nil {
		t.Fatal(err)
	}
	if sub.Mode().Perm() != 0o700 {
		t.Errorf("a directory created with 0777 is %04o, want 0700", sub.Mode().Perm())
	}
	if daemonUmask != 0o077 {
		t.Errorf("daemonUmask = %04o, want 0077", daemonUmask)
	}
}

// TestRunNodeSetsUmaskBeforeAnyStore keeps the call at the top of the
// long-running daemon path, ahead of every phase that opens a store.
func TestRunNodeSetsUmaskBeforeAnyStore(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(src)
	umask := strings.Index(text, "applyDaemonUmask()")
	first := strings.Index(text, "rt.wire")
	if umask < 0 || first < 0 || umask > first {
		t.Fatalf("applyDaemonUmask must run before the first rt.wire phase (umask at %d, phase at %d)", umask, first)
	}
}

// TestBootedNodeCreatesOnlyPrivateFiles starts the real daemon path and
// checks that no file it created in the data directory has an "other" permission
// bit (a few files are written with an explicit 0640 and stay group-readable by
// the daemon's own group), even though the directories were made 0755 by the test.
func TestBootedNodeCreatesOnlyPrivateFiles(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a node subprocess")
	}
	node := newBootNode(t, "private", "")
	node.start(t)
	node.waitForReady(t)
	node.stop(t)

	checked := 0
	err := filepath.WalkDir(node.dataDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !entry.Type().IsRegular() {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		checked++
		if info.Mode().Perm()&0o007 != 0 {
			rel, _ := filepath.Rel(node.dataDir, path)
			t.Errorf("%s has mode %04o", rel, info.Mode().Perm())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked == 0 {
		t.Fatal("the node created no files to check")
	}
}
