//go:build linux || darwin

package updatepolicy

import (
	"encoding/hex"
	"errors"
	"io"
	"os"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// RemoveRootFile removes one file below the root scope. The parent is reached
// through the same anchored, no-follow walk as ReadRootFile and WriteRootFile,
// and the name is unlinked relative to that directory, never through a link.
// A missing parent or file is not an error.
func (scope RootScope) RemoveRootFile(path string) error {
	dir, name, err := openRootFileParent(scope, path, false)
	if errors.Is(err, errAnchorMissing) {
		return nil
	}
	if err != nil {
		return ErrUnsafeStatusDir
	}
	defer dir.Close()
	if err := unix.Unlinkat(int(dir.Fd()), name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return err
	}
	return unix.Fsync(int(dir.Fd()))
}

// rootTempPrefix is the prefix WriteRootFile gives its temp files.
const rootTempPrefix = ".status-"

// RemoveStaleRootTemps removes the temp files WriteRootFile left in dir, a
// directory below the root scope, when a run stopped between creating one and
// renaming it. Only an entry with WriteRootFile's temp name, that is a regular
// file with one link, owned by the scope's user and last changed more than
// olderThan before now, is removed, relative to the directory reached through
// the anchored, no-follow walk. A write in progress is never that old. A
// missing directory is not an error.
func (scope RootScope) RemoveStaleRootTemps(dir string, olderThan time.Duration, now time.Time) error {
	opened, err := openScopedDir(scope, dir, scope.UID, false)
	if errors.Is(err, errAnchorMissing) {
		return nil
	}
	if err != nil {
		return ErrUnsafeStatusDir
	}
	defer opened.Close()
	dupFD, err := unix.Dup(int(opened.Fd()))
	if err != nil {
		return err
	}
	reader := os.NewFile(uintptr(dupFD), "root observation directory")
	// One bounded batch, as the desired-state temp cleanup reads.
	names, err := reader.Readdirnames(256)
	_ = reader.Close()
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	cutoff := now.Add(-olderThan)
	for _, name := range names {
		if !validRootTempName(name) {
			continue
		}
		var stat unix.Stat_t
		if unix.Fstatat(int(opened.Fd()), name, &stat, unix.AT_SYMLINK_NOFOLLOW) != nil || !tempEntryRemovable(&stat, uint32(scope.UID)) {
			continue
		}
		if !time.Unix(stat.Mtim.Unix()).Before(cutoff) {
			continue
		}
		unlinkEntryIfSame(opened, name, uint64(stat.Dev), uint64(stat.Ino))
	}
	return nil
}

func validRootTempName(name string) bool {
	if len(name) != len(rootTempPrefix)+32 || !strings.HasPrefix(name, rootTempPrefix) {
		return false
	}
	_, err := hex.DecodeString(strings.TrimPrefix(name, rootTempPrefix))
	return err == nil
}
