//go:build !windows

package txsource

import (
	"errors"
	"fmt"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

func (w *FolderWriter) existingTargetVerified(path, txid string) (bool, error) {
	if w.beforeExistingOpen != nil {
		if err := w.beforeExistingOpen(); err != nil {
			return false, err
		}
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("open existing folder transaction without following links: %w", err)
	}
	f := os.NewFile(uintptr(fd), path)
	if f == nil {
		_ = unix.Close(fd)
		return false, errors.New("open existing folder transaction: invalid file descriptor")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return false, fmt.Errorf("stat open folder transaction: %w", err)
	}
	if !info.Mode().IsRegular() {
		return false, errors.New("txsource: open transaction path is not a regular file")
	}
	raw, err := io.ReadAll(io.LimitReader(f, w.maxBytes+1))
	if err != nil {
		return false, fmt.Errorf("read existing folder transaction: %w", err)
	}
	return verifyFolderWriteBytes(raw, txid, w.maxBytes) == nil, nil
}
