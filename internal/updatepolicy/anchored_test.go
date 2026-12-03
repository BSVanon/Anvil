//go:build linux

package updatepolicy

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

func TestRootDesiredOperationsRefuseLinkedDataDirectoryOrParent(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	desired := Desired{Enabled: true, DelaySeconds: 1, Generation: 1, UpdatedAt: now.Unix()}
	for _, parentLink := range []bool{false, true} {
		name := "data directory link"
		if parentLink {
			name = "parent link"
		}
		t.Run(name, func(t *testing.T) {
			root := secureTestRoot(t)
			realParent := filepath.Join(root, "real-parent")
			realData := filepath.Join(realParent, "data")
			if err := os.MkdirAll(realData, 0700); err != nil {
				t.Fatal(err)
			}
			dataDir := filepath.Join(root, "data-link")
			if parentLink {
				linkedParent := filepath.Join(root, "parent-link")
				if err := os.Symlink(realParent, linkedParent); err != nil {
					t.Fatal(err)
				}
				dataDir = filepath.Join(linkedParent, "data")
			} else if err := os.Symlink(realData, dataDir); err != nil {
				t.Fatal(err)
			}
			scope := RootScope{Path: root, UID: os.Geteuid()}
			if _, reason, err := scope.ReadDesired(dataDir, os.Geteuid(), now); reason != ReasonUnsafe || !errors.Is(err, ErrUnsafeDataDirectory) {
				t.Fatalf("read reason=%s err=%v", reason, err)
			}
			if unlock, err := scope.LockDesired(dataDir, os.Geteuid()); unlock != nil || !errors.Is(err, ErrUnsafeDataDirectory) {
				t.Fatalf("lock unlock=%v err=%v", unlock != nil, err)
			}
			if err := scope.WriteDesired(dataDir, desired, os.Geteuid(), os.Getegid(), now); !errors.Is(err, ErrUnsafeDataDirectory) {
				t.Fatalf("root write err=%v", err)
			}
			enabled := true
			if _, err := UpdateDesired(dataDir, &enabled, nil, now); !errors.Is(err, ErrUnsafeDataDirectory) {
				t.Fatalf("daemon write err=%v", err)
			}
			if _, err := os.Stat(filepath.Join(realData, DesiredFileName)); !os.IsNotExist(err) {
				t.Fatalf("linked target changed: %v", err)
			}
		})
	}
}

func TestRootDesiredLockRefusesBusyDataDirectory(t *testing.T) {
	root := secureTestRoot(t)
	dataDir := filepath.Join(root, "data")
	if err := os.Mkdir(dataDir, 0700); err != nil {
		t.Fatal(err)
	}
	dir, err := os.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	if err := unix.Flock(int(dir.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	defer unix.Flock(int(dir.Fd()), unix.LOCK_UN)
	unlock, err := (RootScope{Path: root, UID: os.Geteuid()}).LockDesired(dataDir, os.Geteuid())
	if unlock != nil || !errors.Is(err, ErrDataDirectoryBusy) {
		t.Fatalf("unlock=%v err=%v", unlock != nil, err)
	}
}

func TestRootDesiredWriteRefusesWritableDataDirectoryOrAncestor(t *testing.T) {
	for _, writableLeaf := range []bool{false, true} {
		name := "writable ancestor"
		if writableLeaf {
			name = "writable data directory"
		}
		t.Run(name, func(t *testing.T) {
			root := secureTestRoot(t)
			parent := filepath.Join(root, "parent")
			dataDir := filepath.Join(parent, "data")
			if err := os.MkdirAll(dataDir, 0700); err != nil {
				t.Fatal(err)
			}
			unsafeDir := parent
			if writableLeaf {
				unsafeDir = dataDir
			}
			if err := os.Chmod(unsafeDir, 0770); err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC().Truncate(time.Second)
			scope := RootScope{Path: root, UID: os.Geteuid()}
			if unlock, err := scope.LockDesired(dataDir, os.Geteuid()); unlock != nil || !errors.Is(err, ErrUnsafeDataDirectory) {
				t.Fatalf("lock unlock=%v err=%v", unlock != nil, err)
			}
			err := scope.WriteDesired(dataDir, Desired{DelaySeconds: 1, Generation: 1, UpdatedAt: now.Unix()}, os.Geteuid(), os.Getegid(), now)
			if !errors.Is(err, ErrUnsafeDataDirectory) {
				t.Fatalf("err=%v", err)
			}
		})
	}
}

func TestRootWriteStaysInOpenedDataDirectoryWhenPathIsReplaced(t *testing.T) {
	root := secureTestRoot(t)
	dataDir := filepath.Join(root, "data")
	target := filepath.Join(root, "redirect-target")
	for _, dir := range []string{dataDir, target} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	held := filepath.Join(root, "opened-data")
	rootWriteLockedHook = func() {
		if err := os.Rename(dataDir, held); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, dataDir); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { rootWriteLockedHook = nil })
	now := time.Now().UTC().Truncate(time.Second)
	scope := RootScope{Path: root, UID: os.Geteuid()}
	if err := scope.WriteDesired(dataDir, Desired{DelaySeconds: 1, Generation: 1, UpdatedAt: now.Unix()}, os.Geteuid(), os.Getegid(), now); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(held, DesiredFileName)); err != nil {
		t.Fatalf("opened directory was not written: %v", err)
	}
	if _, err := os.Stat(filepath.Join(target, DesiredFileName)); !os.IsNotExist(err) {
		t.Fatalf("replacement target changed: %v", err)
	}
}

func TestRootStatusWritersRefuseLinkedParentWithoutChangingTarget(t *testing.T) {
	root := secureTestRoot(t)
	target := filepath.Join(root, "target")
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "status")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	scope := RootScope{Path: root, UID: os.Geteuid()}
	observed := Observed{PerService: map[string]string{"node": ReasonValid}, Outcome: "disabled", RunningVersion: "test"}
	if err := scope.WriteObserved(filepath.Join(link, "observed.json"), observed); !errors.Is(err, ErrUnsafeStatusDir) {
		t.Fatalf("observed write err=%v", err)
	}
	if err := scope.WriteRootFile(filepath.Join(link, "state.json"), []byte("{}"), 0644); !errors.Is(err, ErrUnsafeStatusDir) {
		t.Fatalf("state write err=%v", err)
	}
	info, err := os.Stat(target)
	if err != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("link target mode=%v err=%v", info.Mode().Perm(), err)
	}
	entries, err := os.ReadDir(target)
	if err != nil || len(entries) != 0 {
		t.Fatalf("link target entries=%v err=%v", entries, err)
	}
}

func TestRootStatusWriterRefusesWritableExistingDirectoryWithoutChmod(t *testing.T) {
	root := secureTestRoot(t)
	dir := filepath.Join(root, "status")
	if err := os.Mkdir(dir, 0777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0777); err != nil {
		t.Fatal(err)
	}
	scope := RootScope{Path: root, UID: os.Geteuid()}
	if err := scope.WriteRootFile(filepath.Join(dir, "state.json"), []byte("{}"), 0644); !errors.Is(err, ErrUnsafeStatusDir) {
		t.Fatalf("err=%v", err)
	}
	info, err := os.Stat(dir)
	if err != nil || info.Mode().Perm() != 0777 {
		t.Fatalf("mode=%v err=%v", info.Mode().Perm(), err)
	}
}

func TestRootWriteReturnsBusyWithinDeadlineWhenDataDirectoryIsLocked(t *testing.T) {
	root := secureTestRoot(t)
	dataDir := filepath.Join(root, "data")
	if err := os.Mkdir(dataDir, 0700); err != nil {
		t.Fatal(err)
	}
	fd, err := unix.Open(dataDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	if err := unix.Flock(fd, unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	started := time.Now()
	err = (RootScope{Path: root, UID: os.Geteuid()}).WriteDesired(dataDir, Desired{DelaySeconds: 1, Generation: 1, UpdatedAt: now.Unix()}, os.Geteuid(), os.Getegid(), now)
	if !errors.Is(err, ErrDataDirectoryBusy) || time.Since(started) > 6*time.Second {
		t.Fatalf("err=%v elapsed=%s", err, time.Since(started))
	}
}

func TestRootWriteRemovesStaleDesiredTemporaryFiles(t *testing.T) {
	root := secureTestRoot(t)
	dataDir := filepath.Join(root, "data")
	if err := os.Mkdir(dataDir, 0700); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(dataDir, ".updates-0123456789abcdef0123456789abcdef")
	if err := os.WriteFile(stale, []byte("stale"), 0600); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if err := (RootScope{Path: root, UID: os.Geteuid()}).WriteDesired(dataDir, Desired{DelaySeconds: 1, Generation: 1, UpdatedAt: now.Unix()}, os.Geteuid(), os.Getegid(), now); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale temporary file remains: %v", err)
	}
}

func TestRootWriteDoesNotModifyTargetWhenTemporaryEntryIsReplaced(t *testing.T) {
	root := secureTestRoot(t)
	dataDir := filepath.Join(root, "data")
	if err := os.Mkdir(dataDir, 0700); err != nil {
		t.Fatal(err)
	}
	otherFile := filepath.Join(dataDir, "other-file")
	if err := os.WriteFile(otherFile, []byte("SENTINEL"), 0600); err != nil {
		t.Fatal(err)
	}
	watch, err := unix.InotifyInit1(unix.IN_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(watch)
	if _, err := unix.InotifyAddWatch(watch, dataDir, unix.IN_CREATE); err != nil {
		t.Fatal(err)
	}
	swapDone := make(chan error, 1)
	go replaceCreatedTemporaryEntry(watch, dataDir, otherFile, swapDone)
	dir, err := openScopedDir(RootScope{Path: root, UID: os.Geteuid()}, dataDir, os.Geteuid(), false)
	if err != nil {
		t.Fatal(err)
	}
	err = atomicWriteAt(dir, DesiredFileName, ".updates-", bytes.Repeat([]byte("x"), 8<<20), 0600, os.Geteuid(), os.Getegid())
	dir.Close()
	if swapErr := <-swapDone; swapErr != nil {
		t.Fatal(swapErr)
	}
	if err == nil {
		t.Fatal("temporary entry replacement was accepted")
	}
	if raw, readErr := os.ReadFile(otherFile); readErr != nil || string(raw) != "SENTINEL" {
		t.Fatalf("otherFile=%q err=%v", raw, readErr)
	}
}

func replaceCreatedTemporaryEntry(watch int, dir, otherFile string, result chan<- error) {
	buf := make([]byte, 4096)
	n, err := unix.Read(watch, buf)
	if err != nil {
		result <- err
		return
	}
	for offset := 0; offset+unix.SizeofInotifyEvent <= n; {
		event := (*unix.InotifyEvent)(unsafe.Pointer(&buf[offset]))
		start := offset + unix.SizeofInotifyEvent
		end := start + int(event.Len)
		name := strings.TrimRight(string(buf[start:end]), "\x00")
		offset = end
		if !strings.HasPrefix(name, ".updates-") {
			continue
		}
		temporary := filepath.Join(dir, name)
		if err := os.Rename(temporary, filepath.Join(dir, "held-open-inode")); err != nil {
			result <- err
			return
		}
		result <- os.Symlink(otherFile, temporary)
		return
	}
	result <- os.ErrNotExist
}

func TestRootWriteRejectsTemporaryFileWithSecondLink(t *testing.T) {
	root := secureTestRoot(t)
	atomicBeforeRenameHook = func(dir *os.File, name string) {
		if err := unix.Linkat(int(dir.Fd()), name, int(dir.Fd()), name+".second", 0); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { atomicBeforeRenameHook = nil })
	now := time.Now().UTC().Truncate(time.Second)
	err := (RootScope{Path: root, UID: os.Geteuid()}).WriteDesired(root, Desired{DelaySeconds: 1, Generation: 1, UpdatedAt: now.Unix()}, os.Geteuid(), os.Getegid(), now)
	if err == nil || !strings.Contains(err.Error(), "temporary file entry changed") {
		t.Fatalf("err=%v", err)
	}
}

func TestRootWriteReportsFinalNameReplacedAfterRename(t *testing.T) {
	root := secureTestRoot(t)
	atomicAfterRenameSyncHook = func(dir *os.File, name string) {
		if err := unix.Unlinkat(int(dir.Fd()), name, 0); err != nil {
			t.Fatal(err)
		}
		fd, err := unix.Openat(int(dir.Fd()), name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW, 0600)
		if err != nil {
			t.Fatal(err)
		}
		_ = unix.Close(fd)
	}
	t.Cleanup(func() { atomicAfterRenameSyncHook = nil })
	now := time.Now().UTC().Truncate(time.Second)
	err := (RootScope{Path: root, UID: os.Geteuid()}).WriteDesired(root, Desired{DelaySeconds: 1, Generation: 1, UpdatedAt: now.Unix()}, os.Geteuid(), os.Getegid(), now)
	if err == nil || !strings.Contains(err.Error(), "final file changed") {
		t.Fatalf("err=%v", err)
	}
}

func secureTestRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	return root
}
