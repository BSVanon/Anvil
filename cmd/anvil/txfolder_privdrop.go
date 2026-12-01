//go:build !windows

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

var (
	txFolderEUID  = os.Geteuid
	txFolderWalk  = walkTxFolderDataDir
	txFolderFstat = unix.Fstat
	txFolderDrop  = dropToTxFolderOwner
)

type txFolderDirIdentity struct {
	device uint64
	inode  uint64
	uid    uint32
	gid    uint32
}

// dropTxFolderPrivileges makes a root-only CLI become the data-directory
// owner before it inspects or creates the configured transaction folder.
func dropTxFolderPrivileges(dataDir string) error {
	if txFolderEUID() != 0 {
		return nil
	}
	identity, err := txFolderWalk(dataDir)
	if err != nil {
		return err
	}
	if identity.uid == 0 {
		return errors.New("refusing to work as root: node.data_dir is owned by root; give it to the service user")
	}
	if err := txFolderDrop(int(identity.gid), int(identity.uid)); err != nil {
		return fmt.Errorf("drop transaction folder privileges: %w", err)
	}
	return verifyTxFolderDataDirIdentity(dataDir, identity)
}

// walkTxFolderDataDir opens every configured path component without following
// links. Root must control every ancestor; the final directory supplies the
// identity and service account used after the privilege drop.
func walkTxFolderDataDir(dataDir string) (txFolderDirIdentity, error) {
	if !filepath.IsAbs(dataDir) {
		return txFolderDirIdentity{}, errors.New("refusing to work as root: node.data_dir must be an absolute path")
	}
	fd, err := unix.Open("/", txFolderPathOpenFlag|unix.O_NOFOLLOW|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return txFolderDirIdentity{}, fmt.Errorf("open node.data_dir root without following symlinks: %w", err)
	}
	defer func() { _ = unix.Close(fd) }()

	components := strings.FieldsFunc(strings.TrimPrefix(dataDir, "/"), func(r rune) bool { return r == '/' })
	if len(components) == 0 {
		return txFolderDirIdentity{}, errors.New("refusing to work as root: node.data_dir is owned by root; give it to the service user")
	}
	for i := 0; i <= len(components); i++ {
		final := i == len(components)
		var stat unix.Stat_t
		if err := txFolderFstat(fd, &stat); err != nil {
			return txFolderDirIdentity{}, fmt.Errorf("inspect node.data_dir component: %w", err)
		}
		if final {
			return txFolderDirIdentity{device: uint64(stat.Dev), inode: stat.Ino, uid: stat.Uid, gid: stat.Gid}, nil
		}
		ancestor := filepath.Join("/", filepath.Join(components[:i]...))
		if err := validateTxFolderAncestor(ancestor, &stat); err != nil {
			return txFolderDirIdentity{}, err
		}

		next, err := openTxFolderDirComponent(fd, components[i])
		if err != nil {
			return txFolderDirIdentity{}, fmt.Errorf("refusing to work as root: node.data_dir component %q is a symlink or not a directory: %w", components[i], err)
		}
		unix.Close(fd)
		fd = next
	}
	panic("unreachable")
}

func validateTxFolderAncestor(path string, stat *unix.Stat_t) error {
	if stat.Uid != 0 {
		return fmt.Errorf("refusing to work as root: node.data_dir ancestor %q is not owned by root", path)
	}
	if stat.Mode&0o022 != 0 {
		return fmt.Errorf("refusing to work as root: node.data_dir ancestor %q is group- or other-writable", path)
	}
	return nil
}

func openTxFolderDirComponent(parent int, name string) (int, error) {
	return unix.Openat(parent, name, txFolderPathOpenFlag|unix.O_NOFOLLOW|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
}

func verifyTxFolderDataDirIdentity(dataDir string, want txFolderDirIdentity) error {
	fd, err := unix.Open(dataDir, txFolderPathOpenFlag|unix.O_NOFOLLOW|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("re-open node.data_dir after dropping privileges: %w", err)
	}
	defer unix.Close(fd)
	var got unix.Stat_t
	if err := txFolderFstat(fd, &got); err != nil {
		return fmt.Errorf("inspect node.data_dir after dropping privileges: %w", err)
	}
	if uint64(got.Dev) != want.device || got.Ino != want.inode {
		return errors.New("refusing node.data_dir: device or inode changed while dropping privileges")
	}
	return nil
}

func dropToTxFolderOwner(gid, uid int) error {
	if err := syscall.Setgroups([]int{}); err != nil {
		return err
	}
	if err := syscall.Setgid(gid); err != nil {
		return err
	}
	return syscall.Setuid(uid)
}
