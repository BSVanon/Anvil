// Package fsutil provides small filesystem helpers.
package fsutil

import "os"

// SyncDir synchronizes a directory and closes its handle.
func SyncDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	if err := dir.Sync(); err != nil {
		_ = dir.Close()
		return err
	}
	return dir.Close()
}
