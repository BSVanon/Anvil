//go:build linux || darwin

package updatepolicy

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// unitRecordLockWait is short on purpose: a record write is best effort and
// must never hold up a root command behind a busy data directory.
const unitRecordLockWait = 100 * time.Millisecond

// WriteUnitRecord stores root's judgment of a node unit in that node's data
// directory with the same anchored, root-owned write as the desired state
// (0644, one link, confirmed after the rename). When the write fails after
// the directory is open, any earlier record is removed, so the node's API
// reports the unit unchecked rather than repeating an outdated judgment.
func (scope RootScope) WriteUnitRecord(dataDir string, ownerUID int, record UnitRecord) error {
	if err := ValidateUnitRecord(record); err != nil {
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
		_ = unix.Unlinkat(int(dir.Fd()), UnitRecordFileName, 0)
		return err
	}
	defer unlockDataDir(dir)
	cleanupDesiredTemps(dir)
	if err := atomicWriteAt(dir, UnitRecordFileName, ".updates-", raw, 0644, scope.UID, -1); err != nil {
		_ = unix.Unlinkat(int(dir.Fd()), UnitRecordFileName, 0)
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
	info, err := os.Stat(path)
	if err != nil {
		return UnitFileFingerprint{}, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return UnitFileFingerprint{}, ErrUnsupportedSystem
	}
	return UnitFileFingerprint{
		Path: path, Device: uint64(stat.Dev), Inode: uint64(stat.Ino), Size: info.Size(), MtimeNs: info.ModTime().UnixNano(),
	}, nil
}
