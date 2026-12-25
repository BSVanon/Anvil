//go:build unix

package main

import (
	"errors"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

func mustMkdirMode(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.Mkdir(path, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

// useRealUID makes the stubbed anvil account the test process's own uid, so
// the temp directories count as owned by the node user.
func useRealUID(t *testing.T) {
	t.Helper()
	lookupDoctorDaemonUser = func(string) (*user.User, error) {
		return &user.User{Username: "anvil", Uid: strconv.Itoa(os.Geteuid()), Gid: strconv.Itoa(os.Getegid())}, nil
	}
}

func TestPrivateDataDirsTightensOwnedDirsOnly(t *testing.T) {
	root := filepath.Join(t.TempDir(), "data")
	mustMkdirMode(t, root, 0o755)
	mustMkdirMode(t, filepath.Join(root, "wallet"), 0o755)
	mustMkdirMode(t, filepath.Join(root, "headers"), 0o750)
	mustMkdirMode(t, filepath.Join(root, "done"), 0o700)
	mustMkdirMode(t, filepath.Join(root, "wallet", "deep"), 0o755) // not an immediate child
	outside := t.TempDir()
	if err := os.Chmod(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "linked")); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "wallet.db")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(file, 0o644); err != nil {
		t.Fatal(err)
	}

	report, err := privateDataDirs(root, os.Geteuid(), true, 0o077)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Changed) != 3 || report.RootForeign || report.ForeignChildren != 0 {
		t.Fatalf("report = %+v, want root, wallet and headers changed", report)
	}
	want := map[string]os.FileMode{
		root: 0o700, filepath.Join(root, "wallet"): 0o700, filepath.Join(root, "headers"): 0o700,
		filepath.Join(root, "done"): 0o700, filepath.Join(root, "wallet", "deep"): 0o755,
		file: 0o644, outside: 0o755,
	}
	for path, mode := range want {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != mode {
			t.Errorf("%s: mode %v, err %v, want %04o", strings.TrimPrefix(path, root), info.Mode().Perm(), err, mode)
		}
	}
	again, err := privateDataDirs(root, os.Geteuid(), true, 0o077)
	if err != nil || len(again.Changed) != 0 {
		t.Fatalf("second run = %+v, %v; it must change nothing", again, err)
	}
}

func TestPrivateDataDirsLeavesDirsOfAnotherUserAlone(t *testing.T) {
	root := filepath.Join(t.TempDir(), "data")
	mustMkdirMode(t, root, 0o755)
	mustMkdirMode(t, filepath.Join(root, "child"), 0o755)
	// Every directory here is owned by this process, so asking for another
	// uid makes all of them "owned by someone else".
	report, err := privateDataDirs(root, os.Geteuid()+1, true, 0o077)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Changed) != 0 || !report.RootForeign || report.ForeignChildren != 1 {
		t.Fatalf("report = %+v, want nothing changed, a foreign accessible root and one foreign child", report)
	}
	for _, path := range []string{root, filepath.Join(root, "child")} {
		if info, _ := os.Stat(path); info.Mode().Perm() != 0o755 {
			t.Errorf("%s was changed to %v", path, info.Mode().Perm())
		}
	}
}

func TestPrivateDataDirsMissingRootIsNotAnError(t *testing.T) {
	if report, err := privateDataDirs(filepath.Join(t.TempDir(), "absent"), os.Geteuid(), true, 0o077); err != nil || len(report.Changed) != 0 {
		t.Fatalf("report = %+v, err = %v", report, err)
	}
}

// A symlinked data directory (a data disk mount) is a legitimate setup: the
// root is resolved once and the target gets the same rules as a plain root.
func TestPrivateDataDirsFollowsALinkedRootOnce(t *testing.T) {
	target := t.TempDir()
	mustMkdirMode(t, filepath.Join(target, "wallet"), 0o755)
	if err := os.Chmod(target, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.Chmod(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(target, "linked")); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "data")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	report, err := privateDataDirs(link, os.Geteuid(), true, 0o077)
	if err != nil || len(report.Changed) != 2 || report.RootForeign || len(report.Failed) != 0 {
		t.Fatalf("report = %+v, err = %v; want the target and its wallet child changed", report, err)
	}
	for _, path := range []string{target, filepath.Join(target, "wallet")} {
		if info, _ := os.Stat(path); info.Mode().Perm() != 0o700 {
			t.Errorf("%s is %v, want 0700", path, info.Mode().Perm())
		}
	}
	if info, _ := os.Stat(outside); info.Mode().Perm() != 0o755 {
		t.Fatalf("a link below the root was followed: %v", info.Mode().Perm())
	}
}

func TestPrivateDataDirsReportsAFailedChmod(t *testing.T) {
	root := filepath.Join(t.TempDir(), "data")
	mustMkdirMode(t, root, 0o700)
	mustMkdirMode(t, filepath.Join(root, "wallet"), 0o755)
	original := dataDirChmod
	t.Cleanup(func() { dataDirChmod = original })
	dataDirChmod = func(int, uint32) error { return syscall.EPERM }
	report, err := privateDataDirs(root, os.Geteuid(), true, 0o077)
	if err != nil || len(report.Failed) != 1 || len(report.Changed) != 0 {
		t.Fatalf("report = %+v, err = %v; want one failed child and nothing counted as changed", report, err)
	}
}

func TestChildMaskLeavesGroupBitsOnChildren(t *testing.T) {
	root := filepath.Join(t.TempDir(), "data")
	mustMkdirMode(t, root, 0o700)
	mustMkdirMode(t, filepath.Join(root, "topics"), 0o750)
	mustMkdirMode(t, filepath.Join(root, "wallet"), 0o705)
	report, err := privateDataDirs(root, os.Geteuid(), true, 0o007)
	if err != nil || len(report.Changed) != 1 {
		t.Fatalf("report = %+v, err = %v; want only the child with an other bit", report, err)
	}
	if info, _ := os.Stat(filepath.Join(root, "topics")); info.Mode().Perm() != 0o750 {
		t.Errorf("topics changed to %v", info.Mode().Perm())
	}
	if info, _ := os.Stat(filepath.Join(root, "wallet")); info.Mode().Perm() != 0o700 {
		t.Errorf("wallet is %v, want 0700", info.Mode().Perm())
	}
}

func TestDeployPreflightCreatesPrivateDataDirs(t *testing.T) {
	stubDeployOwnership(t, nil)
	deployHost.chown = func(string, string) error { return nil }
	root := t.TempDir()
	configDir := filepath.Join(root, "config")
	dataDir := filepath.Join(root, "var", "lib", "anvil")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatal(err)
	}
	captureStdout(t, func() { preflight("a", configDir, dataDir, false) })
	subdirs := []string{"headers", "envelopes", "overlay", "wallet", "invoices", "proofs", "mesh"}
	for _, path := range append([]string{dataDir}, subdirs...) {
		if path != dataDir {
			path = filepath.Join(dataDir, path)
		}
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0o700 {
			t.Errorf("%s: mode %v, err %v, want 0700", strings.TrimPrefix(path, root), info.Mode().Perm(), err)
		}
	}
	if info, err := os.Stat(filepath.Dir(dataDir)); err != nil || info.Mode().Perm() != 0o755 {
		t.Errorf("the data directory's parent must stay reachable: mode %v, err %v", info.Mode().Perm(), err)
	}
}

func TestBootedNodeMakesItsDirectoriesPrivate(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a node subprocess")
	}
	node := newBootNode(t, "tighten", "") // the helper makes the directories 0755
	before, err := os.ReadDir(node.dataDir)
	if err != nil {
		t.Fatal(err)
	}
	node.start(t)
	node.waitForReady(t)
	node.stop(t)
	// A directory the daemon creates itself keeps the mode its code asks for
	// (the declared-topics directory is 0750); the 0700 root hides it. So the
	// check covers the root and every directory that existed before start.
	paths := []string{node.dataDir}
	for _, entry := range before {
		if entry.IsDir() {
			paths = append(paths, filepath.Join(node.dataDir, entry.Name()))
		}
	}
	for _, path := range paths {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s: mode %v, err %v, want no group or other bits", filepath.Base(path), info.Mode().Perm(), err)
		}
	}
	if len(paths) < 5 {
		t.Fatalf("only %d directories were checked", len(paths))
	}
}

func TestStartupTightensBeforeAnyStoreOpens(t *testing.T) {
	src, err := os.ReadFile("header_wire.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(src)
	tighten := strings.Index(text, "tightenDataDirsAtStart(")
	store := strings.Index(text, "headers.NewStoreForNetwork(")
	if tighten < 0 || store < 0 || tighten > store {
		t.Fatalf("tightenDataDirsAtStart must run before the first store opens (at %d, store at %d)", tighten, store)
	}
}

func TestDoctorDataDirPrivacyReportsAndFixes(t *testing.T) {
	stubDaemonAccount(t, os.Getgid(), true)
	useRealUID(t)
	configDir := t.TempDir()
	dataA, dataB := filepath.Join(t.TempDir(), "a"), filepath.Join(t.TempDir(), "b")
	for _, dir := range []string{dataA, dataB} {
		mustMkdirMode(t, dir, 0o755)
		mustMkdirMode(t, filepath.Join(dir, "wallet"), 0o755)
	}
	configA := filepath.Join(configDir, "node-a.toml")
	writeTOML := func(path, dataDir string) {
		if err := os.WriteFile(path, []byte("[node]\ndata_dir = \""+dataDir+"\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeTOML(configA, dataA)
	writeTOML(filepath.Join(configDir, "node-b.toml"), dataB)

	if got := doctorDataDirPrivacy(configA, dataA, false, true); got != 2 {
		t.Fatalf("diagnose-only issues = %d, want 2 (both nodes)", got)
	}
	if info, _ := os.Stat(dataB); info.Mode().Perm() != 0o755 {
		t.Fatalf("diagnose-only changed a mode to %v", info.Mode().Perm())
	}
	if got := doctorDataDirPrivacy(configA, dataA, true, true); got != 0 {
		t.Fatalf("fix issues = %d, want 0", got)
	}
	// Doctor clears every bit on a root and only the "other" bits on a child.
	for path, want := range map[string]os.FileMode{
		dataA: 0o700, filepath.Join(dataA, "wallet"): 0o750, dataB: 0o700, filepath.Join(dataB, "wallet"): 0o750,
	} {
		if info, _ := os.Stat(path); info.Mode().Perm() != want {
			t.Errorf("%s is %v after the fix, want %04o", path, info.Mode().Perm(), want)
		}
	}
	if got := doctorDataDirPrivacy(configA, dataA, true, true); got != 0 {
		t.Fatalf("second run issues = %d, want 0", got)
	}
}

func TestDoctorDataDirPrivacyNeedsRootToFixAndSkipsForeignRoot(t *testing.T) {
	stubDaemonAccount(t, os.Getgid(), false)
	useRealUID(t)
	dir := filepath.Join(t.TempDir(), "data")
	mustMkdirMode(t, dir, 0o755)
	config := filepath.Join(t.TempDir(), "node-a.toml")
	if got := doctorDataDirPrivacy(config, dir, true, true); got != 1 {
		t.Fatalf("non-root fix issues = %d, want 1", got)
	}
	if info, _ := os.Stat(dir); info.Mode().Perm() != 0o755 {
		t.Fatalf("a non-root run changed the mode to %v", info.Mode().Perm())
	}
	// A root directory owned by another account is reported, never chmoded.
	stubDaemonAccount(t, os.Getgid(), true)
	if got := doctorDataDirOne(dir, os.Geteuid()+1, true, true); got != 1 {
		t.Fatalf("foreign root issues = %d, want 1", got)
	}
	if info, _ := os.Stat(dir); info.Mode().Perm() != 0o755 {
		t.Fatalf("a root owned by another uid was changed to %v", info.Mode().Perm())
	}
}

func TestWithRootHintAddsOneLineForPermissionErrorsOfAPlainAccount(t *testing.T) {
	original := effectiveUID
	t.Cleanup(func() { effectiveUID = original })
	denied := &fs.PathError{Op: "open", Path: "x", Err: fs.ErrPermission}

	effectiveUID = func() int { return 1000 }
	got := withRootHint(denied)
	if !errors.Is(got, fs.ErrPermission) || !strings.HasSuffix(got.Error(), "\n"+rootHint) || strings.Count(got.Error(), "sudo") != 1 {
		t.Fatalf("hinted error = %q", got)
	}
	other := errors.New("boom")
	if withRootHint(other) != other || withRootHint(nil) != nil {
		t.Fatal("an error that is not a permission error must pass through")
	}
	effectiveUID = func() int { return 0 }
	if withRootHint(denied) != error(denied) {
		t.Fatal("root's permission errors must pass through")
	}
}

func TestSudoHintAtTheSharedReadPoints(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("a root test process can read a mode 000 directory")
	}
	locked := t.TempDir()
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })

	if err := topicsReadHint(locked); err == nil || !strings.HasSuffix(err.Error(), rootHint) {
		t.Errorf("topic read: %v", err)
	}
	if err := dataDirReadHint(filepath.Join(locked, "updates.desired.json")); err == nil || !strings.HasSuffix(err.Error(), rootHint) {
		t.Errorf("desired-policy read: %v", err)
	}
	if _, err := loadConfigCLI(filepath.Join(locked, "node-a.toml")); err == nil || !strings.HasSuffix(err.Error(), rootHint) {
		t.Errorf("config load: %v", err)
	}
	if err := dataDirReadHint(filepath.Join(t.TempDir(), "absent")); err != nil {
		t.Errorf("a missing path is not a permission error: %v", err)
	}
}
