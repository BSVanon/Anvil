// Package fsutil provides small filesystem helpers.
//
// A NotWritten result leaves the target unchanged. If a staging file
// cannot be removed, the write error includes the cleanup failure.
// Stores must ignore *.tmp staging names when loading records.
package fsutil

import "os"

// Tests can observe the file and directory syncs through this seam.
var syncFile = (*os.File).Sync

// SyncDir synchronizes a directory and closes its handle.
func SyncDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	if err := syncFile(dir); err != nil {
		_ = dir.Close()
		return err
	}
	return dir.Close()
}
