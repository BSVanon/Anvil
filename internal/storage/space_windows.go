//go:build windows

package storage

import "errors"

// DiskFree is unsupported on this system, so a storage cap cannot be
// checked and storage cannot be enabled.
func DiskFree(string) (int64, error) {
	return 0, errors.New("free disk space is unavailable on this system")
}

// DiskID is unsupported on this system.
func DiskID(string) (uint64, error) {
	return 0, errors.New("disk identity is unavailable on this system")
}

func checkWritableDirectory(string) error {
	return errors.New("directory write access check is unavailable on this system")
}
