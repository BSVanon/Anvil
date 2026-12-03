//go:build linux || darwin

package updatepolicy

import (
	"errors"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// ReadDaemonFile reads one bounded regular file from an already recognized
// daemon data directory. The directory walk and final entry are both
// descriptor-anchored and refuse links; non-blocking open keeps special files
// from holding a privileged caller.
func (scope RootScope) ReadDaemonFile(dataDir, name string, ownerUID, ownerGID int, limit int64) ([]byte, error) {
	if name == "" || filepath.Base(name) != name || limit < 0 {
		return nil, ErrUnsafeDataDirectory
	}
	dir, err := openScopedDir(scope, dataDir, ownerUID, false)
	if err != nil {
		return nil, ErrUnsafeDataDirectory
	}
	defer dir.Close()

	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil, os.ErrNotExist
	}
	if err != nil {
		return nil, ErrUnsafeDataDirectory
	}
	file := os.NewFile(uintptr(fd), name)
	defer file.Close()

	var stat unix.Stat_t
	modeOK := func() bool {
		mode := os.FileMode(stat.Mode).Perm()
		ownerOK := int(stat.Uid) == ownerUID && mode&0400 != 0
		groupOK := int(stat.Gid) == ownerGID && mode&0040 != 0
		otherOK := mode&0004 != 0
		return (int(stat.Uid) == ownerUID || int(stat.Uid) == scope.UID) && mode&0022 == 0 && (ownerOK || groupOK || otherOK)
	}
	if unix.Fstat(fd, &stat) != nil || stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Nlink != 1 || !modeOK() || stat.Size > limit {
		return nil, ErrUnsafeDataDirectory
	}
	raw, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || int64(len(raw)) > limit {
		return nil, ErrUnsafeDataDirectory
	}
	return raw, nil
}
