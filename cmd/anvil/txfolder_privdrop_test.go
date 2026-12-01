//go:build !windows

package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func preserveTxFolderPrivilegeHooks(t *testing.T) {
	t.Helper()
	oldEUID, oldWalk, oldFstat, oldDrop := txFolderEUID, txFolderWalk, txFolderFstat, txFolderDrop
	t.Cleanup(func() {
		txFolderEUID, txFolderWalk, txFolderFstat, txFolderDrop = oldEUID, oldWalk, oldFstat, oldDrop
	})
}

func TestTxFolderPrivilegeRefusals(t *testing.T) {
	for _, tc := range []struct {
		name    string
		walk    func(string) (txFolderDirIdentity, error)
		wantErr string
	}{
		{
			name: "symlink component",
			walk: func(string) (txFolderDirIdentity, error) {
				return txFolderDirIdentity{}, errors.New("node.data_dir component is a symlink")
			},
			wantErr: "symlink",
		},
		{
			name: "group-writable ancestor",
			walk: func(string) (txFolderDirIdentity, error) {
				return txFolderDirIdentity{}, errors.New("node.data_dir ancestor is group- or other-writable")
			},
			wantErr: "group- or other-writable",
		},
		{
			name: "root-owned data directory",
			walk: func(string) (txFolderDirIdentity, error) {
				return txFolderDirIdentity{uid: 0}, nil
			},
			wantErr: "node.data_dir is owned by root",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			preserveTxFolderPrivilegeHooks(t)
			txFolderEUID = func() int { return 0 }
			txFolderWalk = tc.walk
			txFolderDrop = func(int, int) error {
				t.Fatal("privilege drop after unsafe data directory")
				return nil
			}
			if err := dropTxFolderPrivileges(t.TempDir()); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("drop error = %v; want %q", err, tc.wantErr)
			}
		})
	}
}

func TestTxFolderPrivilegeRefusesChangedDataDirIdentity(t *testing.T) {
	preserveTxFolderPrivilegeHooks(t)
	txFolderEUID = func() int { return 0 }
	txFolderWalk = func(string) (txFolderDirIdentity, error) {
		return txFolderDirIdentity{device: 11, inode: 12, uid: 123, gid: 456}, nil
	}
	dropped := false
	txFolderDrop = func(gid, uid int) error {
		dropped = gid == 456 && uid == 123
		return nil
	}
	txFolderFstat = func(_ int, stat *unix.Stat_t) error {
		stat.Dev, stat.Ino = 11, 99
		return nil
	}
	err := dropTxFolderPrivileges(t.TempDir())
	if !dropped || err == nil || !strings.Contains(err.Error(), "device or inode changed") {
		t.Fatalf("drop = %v, error = %v; want changed-identity refusal", dropped, err)
	}
}

func TestOpenTxFolderDirComponentRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink(filepath.Join(dir, "missing"), filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	parent, err := unix.Open(dir, txFolderPathOpenFlag|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(parent)
	if fd, err := openTxFolderDirComponent(parent, "link"); err == nil {
		_ = unix.Close(fd)
		t.Fatal("no-follow component open accepted a symlink")
	}
}

func TestWalkTxFolderDataDirReturnsFinalIdentity(t *testing.T) {
	preserveTxFolderPrivilegeHooks(t)
	dataDir := t.TempDir()
	parts := strings.FieldsFunc(strings.TrimPrefix(dataDir, "/"), func(r rune) bool { return r == '/' })
	calls := 0
	txFolderFstat = func(_ int, stat *unix.Stat_t) error {
		stat.Uid, stat.Mode = 0, 0o40555
		if calls == len(parts) {
			stat.Dev, stat.Ino, stat.Uid, stat.Gid = 21, 22, 123, 456
		}
		calls++
		return nil
	}
	got, err := walkTxFolderDataDir(dataDir)
	want := (txFolderDirIdentity{device: 21, inode: 22, uid: 123, gid: 456})
	if err != nil || got != want || calls != len(parts)+1 {
		t.Fatalf("walk = %#v, %v, fstats:%d; want %#v and %d fstats", got, err, calls, want, len(parts)+1)
	}
}

func TestWalkTxFolderDataDirRefusesWritableAncestor(t *testing.T) {
	preserveTxFolderPrivilegeHooks(t)
	calls := 0
	txFolderFstat = func(_ int, stat *unix.Stat_t) error {
		stat.Uid, stat.Mode = 0, 0o40555
		if calls == 1 {
			stat.Mode = 0o40775
		}
		calls++
		return nil
	}
	if _, err := walkTxFolderDataDir("/tmp/not-used"); err == nil || !strings.Contains(err.Error(), "group- or other-writable") {
		t.Fatalf("walk error = %v; want writable-ancestor refusal", err)
	}
}
