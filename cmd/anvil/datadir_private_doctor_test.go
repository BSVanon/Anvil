//go:build unix

package main

import (
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
)

// The root-run topic CLI makes <data>/topics 0750 on purpose; under an
// owner-only root that group bit hides nothing, so doctor must not flag it.
func TestDoctorIgnoresAGroupBitOnAChildUnderAPrivateRoot(t *testing.T) {
	stubDaemonAccount(t, os.Getgid(), true)
	useRealUID(t)
	root := filepath.Join(t.TempDir(), "data")
	mustMkdirMode(t, root, 0o700)
	mustMkdirMode(t, filepath.Join(root, "topics"), 0o750)
	if got := doctorDataDirOne(root, os.Geteuid(), true, true); got != 0 {
		t.Fatalf("issues = %d, want 0", got)
	}
	if info, _ := os.Stat(filepath.Join(root, "topics")); info.Mode().Perm() != 0o750 {
		t.Fatalf("doctor changed topics to %v", info.Mode().Perm())
	}
}

func TestDoctorFixClearsOtherBitsOnChildrenAndAllBitsOnTheRoot(t *testing.T) {
	stubDaemonAccount(t, os.Getgid(), true)
	useRealUID(t)
	root := filepath.Join(t.TempDir(), "data")
	mustMkdirMode(t, root, 0o750)
	mustMkdirMode(t, filepath.Join(root, "topics"), 0o750)
	mustMkdirMode(t, filepath.Join(root, "wallet"), 0o755)
	if got := doctorDataDirOne(root, os.Geteuid(), true, true); got != 0 {
		t.Fatalf("issues = %d, want 0 after the fix", got)
	}
	for path, want := range map[string]os.FileMode{root: 0o700, filepath.Join(root, "topics"): 0o750, filepath.Join(root, "wallet"): 0o750} {
		if info, _ := os.Stat(path); info.Mode().Perm() != want {
			t.Errorf("%s is %v, want %04o", filepath.Base(path), info.Mode().Perm(), want)
		}
	}
}

// A chmod that fails must never be reported as "now owner-only".
func TestDoctorFixThatDoesNotStickIsAFailure(t *testing.T) {
	stubDaemonAccount(t, os.Getgid(), true)
	useRealUID(t)
	root := filepath.Join(t.TempDir(), "data")
	mustMkdirMode(t, root, 0o700)
	mustMkdirMode(t, filepath.Join(root, "wallet"), 0o755)
	original := dataDirChmod
	t.Cleanup(func() { dataDirChmod = original })
	dataDirChmod = func(int, uint32) error { return syscall.EPERM }
	if got := doctorDataDirOne(root, os.Geteuid(), true, true); got == 0 {
		t.Fatal("a fix whose chmod failed was reported as fixed")
	}
}

func TestDoctorFollowsASymlinkedDataRoot(t *testing.T) {
	stubDaemonAccount(t, os.Getgid(), true)
	useRealUID(t)
	target := filepath.Join(t.TempDir(), "disk")
	mustMkdirMode(t, target, 0o755)
	mustMkdirMode(t, filepath.Join(target, "wallet"), 0o755)
	link := filepath.Join(t.TempDir(), "data")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if got := doctorDataDirOne(link, os.Geteuid(), false, true); got != 1 {
		t.Fatalf("diagnose-only issues = %d, want 1", got)
	}
	if got := doctorDataDirOne(link, os.Geteuid(), true, true); got != 0 {
		t.Fatalf("fix issues = %d, want 0", got)
	}
	if info, _ := os.Stat(target); info.Mode().Perm() != 0o700 {
		t.Fatalf("the mount target is %v, want 0700", info.Mode().Perm())
	}
}

// The unit runs with Group=anvil, so the config file's group is the anvil
// group's gid, not the anvil user's primary gid.
func TestDoctorConfigFileUsesTheAnvilGroupNotThePrimaryGroup(t *testing.T) {
	stubDaemonAccount(t, os.Getgid(), true)
	lookupDoctorDaemonUser = func(string) (*user.User, error) {
		return &user.User{Username: "anvil", Uid: "999", Gid: strconv.Itoa(os.Getgid() + 7)}, nil
	}
	var chownedTo = -1
	configSecretChown = func(file *os.File, gid int) error { chownedTo = gid; return nil }
	path := writeNodeTOML(t, secretTOML, 0o644)
	if got := doctorConfigFilePrivacy(path, true, true); got != 0 {
		t.Fatalf("issues = %d, want 0", got)
	}
	if chownedTo != os.Getgid() {
		t.Fatalf("the file was given group %d, want the anvil group %d", chownedTo, os.Getgid())
	}
}

func TestDoctorConfigFileWithoutAnvilGroupIsLeftUnchanged(t *testing.T) {
	stubDaemonAccount(t, os.Getgid(), true)
	lookupDoctorDaemonGroup = func(string) (*user.Group, error) { return nil, user.UnknownGroupError("anvil") }
	path := writeNodeTOML(t, secretTOML, 0o644)
	if got := doctorConfigFilePrivacy(path, true, true); got != 1 {
		t.Fatalf("issues = %d, want 1", got)
	}
	if mode := modeOf(t, path); mode != 0o644 {
		t.Fatalf("mode = %04o, want the file left at 0644", mode)
	}
}
