//go:build linux || darwin

package updatepolicy

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// unitRecordLockWait is short on purpose: a record write is best effort and
// must never hold up a root command behind a busy data directory.
const unitRecordLockWait = 100 * time.Millisecond

// WriteUnitRecord stores root's judgment of a node unit in that node's data
// directory with the same anchored, root-owned write as the desired state
// (0644, one link, confirmed after the rename). A failed invocation removes
// only an object that same invocation created; a busy lock changes nothing.
func (scope RootScope) WriteUnitRecord(dataDir string, ownerUID int, record UnitRecord) error {
	if err := validateRootUnitRecord(record); err != nil {
		return err
	}
	raw, err := json.Marshal(record)
	if err != nil || len(raw) > MaxUnitRecordSize {
		return errInvalidUnitRecord
	}
	dir, err := openScopedDir(scope, dataDir, ownerUID, false)
	if err != nil {
		return ErrUnsafeDataDirectory
	}
	defer dir.Close()
	if err := lockDataDirUntil(dir, time.Now().Add(unitRecordLockWait)); err != nil {
		return err
	}
	defer unlockDataDir(dir)
	cleanupDesiredTempsOwnedBy(dir, scope.UID)
	if err := atomicWriteAt(dir, UnitRecordFileName, ".updates-", raw, 0644, scope.UID, -1); err != nil {
		return err
	}
	return nil
}

// ReadUnitRecord is the daemon's read of root's record in its own data
// directory. Only a regular, single-link file owned by root and writable by
// no one else is read; a missing record is os.ErrNotExist.
func (scope RootScope) ReadUnitRecord(dataDir string, ownerUID int) (UnitRecord, error) {
	dir, err := openDaemonDataDir(dataDir, ownerUID)
	if err != nil {
		return UnitRecord{}, ErrUnsafeDataDirectory
	}
	defer dir.Close()
	fd, err := unix.Openat(int(dir.Fd()), UnitRecordFileName, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if errors.Is(err, unix.ENOENT) {
		return UnitRecord{}, os.ErrNotExist
	}
	if err != nil {
		return UnitRecord{}, errInvalidUnitRecord
	}
	file := os.NewFile(uintptr(fd), UnitRecordFileName)
	defer file.Close()
	var stat unix.Stat_t
	if unix.Fstat(fd, &stat) != nil || stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Nlink != 1 ||
		int(stat.Uid) != scope.UID || stat.Mode&0022 != 0 || stat.Size > MaxUnitRecordSize {
		return UnitRecord{}, errInvalidUnitRecord
	}
	raw, err := io.ReadAll(io.LimitReader(file, MaxUnitRecordSize+1))
	if err != nil {
		return UnitRecord{}, errInvalidUnitRecord
	}
	return ParseUnitRecord(raw)
}

// StatUnitFile fingerprints a unit file as the path resolves, the way
// systemd reads it.
func StatUnitFile(path string) (UnitFileFingerprint, error) {
	return statUnitFileNoLinks(path, -1, -1)
}

// StatUnitFileForDaemon fingerprints a unit file only when the daemon account
// could read the same regular file directly.
func StatUnitFileForDaemon(path string, daemonUID, daemonGID int) (UnitFileFingerprint, error) {
	return statUnitFileNoLinks(path, daemonUID, daemonGID)
}

func statUnitFileNoLinks(path string, daemonUID, daemonGID int) (fingerprint UnitFileFingerprint, returnErr error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return fingerprint, ErrUnsafeDataDirectory
	}
	fd, err := unix.Open(string(filepath.Separator), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fingerprint, err
	}
	defer func() {
		if fd >= 0 {
			_ = unix.Close(fd)
		}
	}()
	if daemonUID >= 0 && !directorySearchableBy(fd, daemonUID, daemonGID) {
		return fingerprint, ErrUnsafeDataDirectory
	}
	parts := strings.Split(strings.TrimPrefix(path, string(filepath.Separator)), string(filepath.Separator))
	for index, part := range parts {
		flags := unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_CLOEXEC
		if index < len(parts)-1 {
			flags |= unix.O_DIRECTORY
		} else {
			flags |= unix.O_NONBLOCK
		}
		next, openErr := unix.Openat(fd, part, flags, 0)
		if openErr != nil {
			return fingerprint, openErr
		}
		_ = unix.Close(fd)
		fd = next
		if index < len(parts)-1 && daemonUID >= 0 && !directorySearchableBy(fd, daemonUID, daemonGID) {
			return fingerprint, ErrUnsafeDataDirectory
		}
	}
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil || stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Nlink != 1 ||
		(daemonUID >= 0 && !permissionBitFor(uint32(stat.Uid), uint32(stat.Gid), os.FileMode(stat.Mode).Perm(), daemonUID, daemonGID, 0400, 0040, 0004)) {
		return fingerprint, ErrUnsafeDataDirectory
	}
	file := os.NewFile(uintptr(fd), path)
	info, err := file.Stat()
	closeErr := file.Close()
	fd = -1
	if err != nil {
		return fingerprint, err
	}
	if closeErr != nil {
		return fingerprint, closeErr
	}
	return UnitFileFingerprint{Path: path, Device: uint64(stat.Dev), Inode: uint64(stat.Ino), Size: info.Size(), MtimeNs: info.ModTime().UnixNano()}, nil
}

func directorySearchableBy(fd, uid, gid int) bool {
	if uid == 0 {
		return true
	}
	var stat unix.Stat_t
	return unix.Fstat(fd, &stat) == nil && stat.Mode&unix.S_IFMT == unix.S_IFDIR &&
		permissionBitFor(uint32(stat.Uid), uint32(stat.Gid), os.FileMode(stat.Mode).Perm(), uid, gid, 0100, 0010, 0001)
}

func permissionBitFor(ownerUID, ownerGID uint32, mode os.FileMode, uid, gid int, owner, group, other os.FileMode) bool {
	switch {
	case int(ownerUID) == uid:
		return mode&owner != 0
	case int(ownerGID) == gid:
		return mode&group != 0
	default:
		return mode&other != 0
	}
}
