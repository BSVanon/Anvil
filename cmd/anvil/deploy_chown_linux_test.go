package main

import (
	"context"
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// otherGroup returns a group this user belongs to besides its own, so a
// real chown to it needs no privilege and is visible on the file.
func otherGroup(t *testing.T) int {
	t.Helper()
	groups, err := os.Getgroups()
	if err != nil {
		t.Skip("the user's groups cannot be read")
	}
	for _, gid := range groups {
		if gid != os.Getgid() {
			return gid
		}
	}
	t.Skip("the user has no second group to change files to")
	return 0
}

func fileGroup(t *testing.T, path string) int {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return int(info.Sys().(*syscall.Stat_t).Gid)
}

func write(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A file with a second hard link, planted in the tree, is the same file as
// one outside it: a recursive chown must not change it.
func TestChownTreeLeavesMultiplyLinkedFiles(t *testing.T) {
	alt := otherGroup(t)
	root := t.TempDir()
	tree, outside := filepath.Join(root, "data"), filepath.Join(root, "outside")
	write(t, filepath.Join(tree, "wallet", "keep"))
	write(t, filepath.Join(outside, "secret"))
	if err := os.Link(filepath.Join(outside, "secret"), filepath.Join(tree, "wallet", "planted")); err != nil {
		t.Skipf("hard links are not allowed here: %v", err)
	}
	left, err := chownTree(context.Background(), tree, -1, alt)
	if err != nil {
		t.Fatal(err)
	}
	if g := fileGroup(t, filepath.Join(outside, "secret")); g == alt {
		t.Fatalf("the file outside the tree was changed through its hard link")
	}
	if want := filepath.Join(tree, "wallet", "planted"); len(left) != 1 || left[0] != want {
		t.Fatalf("left=%v, want [%s]", left, want)
	}
	for _, path := range []string{tree, filepath.Join(tree, "wallet"), filepath.Join(tree, "wallet", "keep")} {
		if g := fileGroup(t, path); g != alt {
			t.Errorf("%s keeps group %d, want %d", path, g, alt)
		}
	}
}

// A tree with no links gets exactly what chown -R gives: every directory,
// file and symlink (the link itself) changes, and nothing is left over.
func TestChownTreeChangesACleanTreeAndNotSymlinkTargets(t *testing.T) {
	alt := otherGroup(t)
	root := t.TempDir()
	tree, outside := filepath.Join(root, "data"), filepath.Join(root, "outside")
	write(t, filepath.Join(tree, "a", "b", "file"))
	write(t, filepath.Join(tree, "top"))
	write(t, filepath.Join(outside, "target"))
	if err := os.Symlink(filepath.Join(outside, "target"), filepath.Join(tree, "a", "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(tree, "dirlink")); err != nil {
		t.Fatal(err)
	}
	left, err := chownTree(context.Background(), tree, -1, alt)
	if err != nil || len(left) != 0 {
		t.Fatalf("left=%v err=%v", left, err)
	}
	for _, rel := range []string{".", "a", "a/b", "a/b/file", "top", "a/link", "dirlink"} {
		if g := fileGroup(t, filepath.Join(tree, rel)); g != alt {
			t.Errorf("%s: group %d, want %d", rel, g, alt)
		}
	}
	for _, path := range []string{outside, filepath.Join(outside, "target")} {
		if g := fileGroup(t, path); g == alt {
			t.Errorf("%s was changed through a symlink", path)
		}
	}
}

func TestChownTreeNamesNoLinkedFileThatIsAlreadyRight(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "t", "a"))
	if err := os.Link(filepath.Join(root, "t", "a"), filepath.Join(root, "t", "b")); err != nil {
		t.Skip(err)
	}
	left, err := chownTree(context.Background(), filepath.Join(root, "t"), -1, os.Getgid())
	if err != nil || len(left) != 0 {
		t.Fatalf("left=%v err=%v", left, err)
	}
}

// A directory swapped for a symlink while the walk runs is not followed.
func TestChownTreeDoesNotFollowADirectorySwappedForASymlink(t *testing.T) {
	alt := otherGroup(t)
	root := t.TempDir()
	tree, outside := filepath.Join(root, "data"), filepath.Join(root, "outside")
	write(t, filepath.Join(tree, "swap", "file"))
	write(t, filepath.Join(outside, "secret"))
	walk := &ownershipWalk{ctx: context.Background(), uid: -1, gid: alt, chown: chownOpenFile}
	swapped := false
	walk.chown = func(fd, uid, gid int) error {
		if !swapped {
			swapped = true
			if err := os.RemoveAll(filepath.Join(tree, "swap")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, filepath.Join(tree, "swap")); err != nil {
				t.Fatal(err)
			}
		}
		return chownOpenFile(fd, uid, gid)
	}
	if _, err := walk.run(tree); err != nil {
		t.Fatal(err)
	}
	if !swapped {
		t.Fatal("the swap never happened")
	}
	if g := fileGroup(t, filepath.Join(outside, "secret")); g == alt {
		t.Fatal("the swapped symlink was followed out of the tree")
	}
	if g := fileGroup(t, filepath.Join(tree, "swap")); g != alt {
		t.Fatalf("the swapped-in symlink itself has group %d, want %d", g, alt)
	}
}

func TestChownTreeStopsAtItsBudget(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"a", "b", "c", "d"} {
		write(t, filepath.Join(root, "t", name, "f"))
	}
	expired, cancelExpired := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancelExpired()
	time.Sleep(time.Millisecond)
	if _, err := chownTree(expired, filepath.Join(root, "t"), -1, 12345); !errors.Is(err, errOwnershipTimeout) {
		t.Fatalf("an expired budget: err=%v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	touched := 0
	walk := &ownershipWalk{ctx: ctx, uid: -1, gid: 12345}
	walk.chown = func(int, int, int) error {
		if touched++; touched == 3 {
			cancel()
		}
		return nil
	}
	if _, err := walk.run(filepath.Join(root, "t")); !errors.Is(err, errOwnershipTimeout) || touched != 3 {
		t.Fatalf("a cancelled walk went on: touched=%d err=%v", touched, err)
	}
}

func TestChownRecursiveErrorsAreFixed(t *testing.T) {
	err := chownRecursive(t.TempDir(), "no-such-user-s26")
	if err == nil || err.Error() != "set data directory ownership" {
		t.Fatalf("err=%v", err)
	}
	saved := deployOwnershipBudget
	t.Cleanup(func() { deployOwnershipBudget = saved })
	deployOwnershipBudget = time.Nanosecond
	time.Sleep(time.Millisecond)
	current, lookupErr := currentAccountName()
	if lookupErr != nil {
		t.Skip(lookupErr)
	}
	err = chownRecursive(t.TempDir(), current)
	if !errors.Is(err, errOwnershipTimeout) {
		t.Fatalf("err=%v", err)
	}
}

func TestOwnershipTimeoutFlag(t *testing.T) {
	if got := parseDeployOptions([]string{"--ownership-timeout", "90s"}).ownershipTimeout; got != 90*time.Second {
		t.Fatalf("got %v", got)
	}
	if got := parseDeployOptions(nil).ownershipTimeout; got != 30*time.Minute {
		t.Fatalf("default %v", got)
	}
}

func currentAccountName() (string, error) {
	account, err := user.Current()
	if err != nil {
		return "", err
	}
	if _, err := user.LookupGroup(account.Username); err != nil {
		return "", err
	}
	return account.Username, nil
}
