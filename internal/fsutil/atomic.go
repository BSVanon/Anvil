package fsutil

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

type WriteStep string

const dirSyncStep = "dir_sync"

const (
	WriteTempWrite WriteStep = "temp_write"
	WriteFileSync  WriteStep = "file_sync"
	WriteRename    WriteStep = "rename"
	WriteDirSync   WriteStep = dirSyncStep
)

// ErrDirSyncUncertain means the file change succeeded but syncing its directory failed.
var ErrDirSyncUncertain = errors.New("fsync directory after rename")

type WriteOptions struct {
	Perm     os.FileMode
	UID, GID int                   // -1 leaves the owner unchanged; chown is best effort.
	Check    func() error          // Runs after staging, just before rename.
	Before   func(WriteStep) error // Runs immediately before each persistence step.
	Staged   func(os.FileInfo)     // Receives the temporary file's identity after sync.
}

type persistenceError struct {
	step string
	err  error
}

func (e *persistenceError) Error() string { return e.err.Error() }
func (e *persistenceError) Unwrap() error { return e.err }

func wrapPersistenceError(step string, cause error) error {
	return &persistenceError{step: step, err: cause}
}

func dirSyncError(err error) error {
	return wrapPersistenceError(dirSyncStep, fmt.Errorf("%w: %w", ErrDirSyncUncertain, err))
}

// WriteFileAtomic stages, syncs and renames a file, then syncs the containing
// directory. An existing file's owner and group are preserved on a best-effort
// basis. For a fresh file, UID and GID in the options are used instead.
func WriteFileAtomic(path string, data []byte, o WriteOptions) error {
	perm, newUID, newGID, check, before, staged := o.Perm, o.UID, o.GID, o.Check, o.Before, o.Staged
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp")
	if err != nil {
		return wrapPersistenceError(string(WriteTempWrite), fmt.Errorf("create staging file: %w", err))
	}
	tmpPath := tmp.Name()
	discard := func(step WriteStep, err error) error {
		if cleanupErr := os.Remove(tmpPath); cleanupErr != nil && !errors.Is(cleanupErr, os.ErrNotExist) {
			err = errors.Join(err, fmt.Errorf("remove staging file: %w", cleanupErr))
		}
		return wrapPersistenceError(string(step), err)
	}
	if before == nil {
		before = func(WriteStep) error { return nil }
	}
	if err := before(WriteTempWrite); err != nil {
		_ = tmp.Close()
		return discard(WriteTempWrite, err)
	}

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return discard(WriteTempWrite, fmt.Errorf("write staging file: %w", err))
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return discard(WriteTempWrite, fmt.Errorf("chmod staging file: %w", err))
	}

	uid, gid := newUID, newGID
	if existing, statErr := os.Stat(path); statErr == nil {
		if u, g, ok := StatOwner(existing); ok {
			uid, gid = u, g
		}
	}
	if uid >= 0 || gid >= 0 {
		_ = tmp.Chown(uid, gid) // best effort — see the doc comment above
	}

	if err := before(WriteFileSync); err != nil {
		_ = tmp.Close()
		return discard(WriteFileSync, err)
	}
	if err := syncFile(tmp); err != nil {
		_ = tmp.Close()
		return discard(WriteFileSync, fmt.Errorf("fsync staging file: %w", err))
	}
	if staged != nil {
		info, err := tmp.Stat()
		if err != nil {
			_ = tmp.Close()
			return discard(WriteFileSync, fmt.Errorf("stat staging file: %w", err))
		}
		staged(info)
	}
	if err := tmp.Close(); err != nil {
		return discard(WriteFileSync, fmt.Errorf("close staging file: %w", err))
	}
	if err := before(WriteRename); err != nil {
		return discard(WriteRename, err)
	}
	if check != nil {
		if err := check(); err != nil {
			return discard(WriteRename, err)
		}
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return discard(WriteRename, fmt.Errorf("rename staging file: %w", err))
	}
	if err := before(WriteDirSync); err != nil {
		return dirSyncError(err)
	}
	if err := SyncDir(dir); err != nil {
		return dirSyncError(err)
	}
	return nil
}

type RemoveStep string

const (
	RemoveFile    RemoveStep = "remove"
	RemoveDirSync RemoveStep = dirSyncStep
)

// RemoveDurable removes path and syncs its containing directory. The sync is
// required even if the file was already absent.
func RemoveDurable(path string, before func(RemoveStep) error) error {
	if before != nil {
		if err := before(RemoveFile); err != nil {
			return wrapPersistenceError(string(RemoveFile), err)
		}
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return wrapPersistenceError(string(RemoveFile), fmt.Errorf("remove file: %w", err))
	}
	if before != nil {
		if err := before(RemoveDirSync); err != nil {
			return dirSyncError(err)
		}
	}
	if err := SyncDir(filepath.Dir(path)); err != nil {
		return dirSyncError(err)
	}
	return nil
}

type Durability uint8

const (
	Committed Durability = iota + 1
	NotWritten
	Uncertain
)

// Classify reports the durability of a write or remove result.
func Classify(err error) Durability {
	if err == nil {
		return Committed
	}
	var failure *persistenceError
	if errors.As(err, &failure) && failure.step == dirSyncStep {
		return Uncertain
	}
	return NotWritten
}
