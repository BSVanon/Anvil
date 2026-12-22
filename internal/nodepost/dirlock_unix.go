//go:build unix

package nodepost

import (
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// DirLock serializes offline replacement with daemon ownership of the same
// data directory. The lock file is retained across shutdown.
type DirLock struct {
	file *os.File
	dir  string
}

func LockDataDir(dir string) (*DirLock, error) {
	return lockDirFile(dir, "nodepost.lock", unix.LOCK_EX|unix.LOCK_NB)
}

func lockJournal(dir string) (*DirLock, error) {
	return lockDirFile(dir, "nodepost-journal.lock", unix.LOCK_EX)
}

func lockDirFile(dir, name string, mode int) (*DirLock, error) {
	path := filepath.Join(dir, name)
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_CREAT|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, ErrNotWritten
	}
	f := os.NewFile(uintptr(fd), path)
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		f.Close()
		return nil, ErrNotWritten
	}
	if err := unix.Flock(int(f.Fd()), mode); err != nil {
		f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, ErrDaemonRunning
		}
		return nil, ErrNotWritten
	}
	return &DirLock{file: f, dir: filepath.Clean(dir)}, nil
}

func (l *DirLock) Close() {
	_ = l.file.Close()
	l.file = nil
}
