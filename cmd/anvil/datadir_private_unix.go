//go:build unix

package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// dataDirReport is what one pass over a data directory found. Paths are for
// the local log and the root-only doctor, never a public surface.
type dataDirReport struct {
	Changed         []string // owned directories with bits to clear (cleared when apply is set)
	Failed          []string // owned directories whose mode could not be changed
	RootForeign     bool     // the root is not owned by uid and is group- or world-accessible
	ForeignChildren int      // child directories owned by another uid, left alone
}

// dataDirChmod changes a mode through an open descriptor; a test replaces it
// to inject a failure.
var dataDirChmod = syscall.Fchmod

// privateDataDirs finds, and with apply clears, access bits on the data
// directory root and each immediate child directory, but only for directories
// owned by uid. The root loses every group and other bit; a child loses the
// bits in childMask (0o077 for the daemon, 0o007 for doctor, since a group bit
// on a child is hidden by the owner-only root). A symlinked root, such as a
// data disk mount, is resolved once and the resolved directory gets the same
// rules. It never follows a link below the root, never touches a file, never
// recurses. A child owned by another uid is counted and left alone. A change
// that fails is listed in Failed. A missing root is not an error.
func privateDataDirs(dataDir string, uid int, apply bool, childMask uint32) (dataDirReport, error) {
	var report dataDirReport
	root, err := filepath.EvalSymlinks(dataDir)
	if os.IsNotExist(err) {
		return report, nil
	}
	if err != nil {
		return report, err
	}
	rootChanged, rootOwned, err := tightenDir(root, uid, apply, 0o077)
	if os.IsNotExist(err) {
		return report, nil
	}
	if err != nil {
		if rootOwned {
			report.Failed = append(report.Failed, dataDir)
		}
		return report, err
	}
	if rootChanged {
		report.Changed = append(report.Changed, dataDir)
	}
	if !rootOwned {
		report.RootForeign = dirAccessibleToOthers(root)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return report, err
	}
	for _, entry := range entries {
		if entry.Type()&fs.ModeSymlink != 0 || !entry.IsDir() {
			continue
		}
		child := filepath.Join(root, entry.Name())
		changed, owned, err := tightenDir(child, uid, apply, childMask)
		switch {
		case err != nil && os.IsNotExist(err):
			continue // vanished: not this pass's to fix
		case err != nil:
			report.Failed = append(report.Failed, child)
		case !owned:
			report.ForeignChildren++
		case changed:
			report.Changed = append(report.Changed, child)
		}
	}
	return report, nil
}

// tightenDir opens the directory without following a link, checks the
// opened descriptor's owner, and clears the clear bits through that
// descriptor, so the directory checked is the directory changed.
func tightenDir(path string, uid int, apply bool, clear uint32) (changed, owned bool, err error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		if err == syscall.ELOOP || err == syscall.ENOTDIR {
			return false, false, nil // a link or not a directory: skipped
		}
		return false, false, &fs.PathError{Op: "open", Path: path, Err: err}
	}
	defer syscall.Close(fd)
	var stat syscall.Stat_t
	if err := syscall.Fstat(fd, &stat); err != nil {
		return false, false, &fs.PathError{Op: "stat", Path: path, Err: err}
	}
	if int(stat.Uid) != uid {
		return false, false, nil
	}
	mode := uint32(stat.Mode) & 0o7777
	if mode&clear == 0 {
		return false, true, nil
	}
	if apply {
		if err := dataDirChmod(fd, mode&^clear); err != nil {
			return false, true, &fs.PathError{Op: "chmod", Path: path, Err: err}
		}
	}
	return true, true, nil
}

func dirAccessibleToOthers(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir() && info.Mode().Perm()&0o077 != 0
}
