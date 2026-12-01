//go:build linux || darwin

package updatepolicy

import (
	"errors"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

func lockDataDir(dir *os.File) error {
	return unix.Flock(int(dir.Fd()), unix.LOCK_EX)
}

func lockDataDirUntil(dir *os.File, deadline time.Time) error {
	for {
		err := unix.Flock(int(dir.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) {
			return err
		}
		if !time.Now().Before(deadline) {
			return ErrDataDirectoryBusy
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func unlockDataDir(dir *os.File) {
	_ = unix.Flock(int(dir.Fd()), unix.LOCK_UN)
}
