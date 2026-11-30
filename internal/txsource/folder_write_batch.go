package txsource

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// PutBatch stores valid items and synchronizes its directory once after all
// changes. Invalid items never create a temporary file. If stop returns true
// between items, results contains only the items already processed.
func (w *FolderWriter) PutBatch(items []PutItem, stop func() bool) (results []PutResult, retErr error) {
	if w == nil || w.dir == "" {
		return nil, errors.New("txsource: folder writer is not configured")
	}
	if len(items) > BatchMaxItems {
		return nil, ErrBatchTooLarge
	}
	var total int64
	for _, item := range items {
		total += int64(len(item.Raw))
		if total > BatchMaxBytes {
			return nil, ErrBatchTooLarge
		}
	}

	changed := false
	defer func() {
		if changed {
			if err := w.syncDir(w.dir); retErr == nil && err != nil {
				retErr = err
			}
		}
	}()
	for i, item := range items {
		if i > 0 && stop != nil && stop() {
			return results, ErrBatchStopped
		}
		result := PutResult{TxID: item.TxID}
		switch {
		case int64(len(item.Raw)) > w.maxBytes:
			result.Status = StatusTooLarge
		case !ValidTxid(item.TxID):
			result.Status = StatusInvalid
		default:
			err := verifyFolderWriteBytes(item.Raw, item.TxID, w.maxBytes)
			switch {
			case err == nil:
			case errors.Is(err, errFolderWriteTooLarge):
				result.Status = StatusTooLarge
			case errors.Is(err, ErrMismatch):
				result.Status = StatusMismatch
			default:
				result.Status = StatusInvalid
			}
		}
		if result.Status != "" {
			results = append(results, result)
			continue
		}
		status, didChange, err := w.putVerified(item)
		if err != nil {
			return results, err
		}
		result.Status = status
		results = append(results, result)
		changed = changed || didChange
	}
	return results, nil
}

func (w *FolderWriter) putVerified(item PutItem) (ResultStatus, bool, error) {
	target := folderPath(w.dir, item.TxID)
	info, statErr := os.Lstat(target)
	if statErr == nil {
		if !info.Mode().IsRegular() {
			return "", false, errors.New("txsource: transaction path is not a regular file")
		}
		verified, err := w.existingTargetVerified(target, item.TxID)
		if err != nil {
			return "", false, err
		}
		if verified {
			return StatusExists, false, nil
		}
	} else if !errors.Is(statErr, fs.ErrNotExist) {
		return "", false, fmt.Errorf("stat folder transaction: %w", statErr)
	}

	if free, err := w.freeBytes(w.dir); err != nil {
		return "", false, fmt.Errorf("check folder free space: %w", err)
	} else if free < w.minFree {
		return StatusNoSpace, false, nil
	}
	status := StatusWritten
	if statErr == nil {
		status = StatusRepaired
	}
	if err := w.writeTempAndRename(target, item.Raw); err != nil {
		if errors.Is(err, syscall.ENOSPC) {
			return StatusNoSpace, false, nil
		}
		return "", false, err
	}
	return status, true, nil
}

func (w *FolderWriter) writeTempAndRename(target string, raw []byte) (err error) {
	for attempts := 0; attempts < 10; attempts++ {
		var random [16]byte
		if _, err := rand.Read(random[:]); err != nil {
			return fmt.Errorf("name folder temporary file: %w", err)
		}
		temp := filepath.Join(w.dir, fmt.Sprintf(".txfolder-%x", random))
		f, err := os.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("create folder temporary file: %w", err)
		}
		return w.finishTempAndRename(f, temp, target, raw)
	}
	return errors.New("create folder temporary file: too many name collisions")
}

func (w *FolderWriter) finishTempAndRename(f *os.File, temp, target string, raw []byte) (err error) {
	remove := true
	defer func() {
		if remove {
			_ = os.Remove(temp)
		}
	}()
	if err := f.Chmod(0o644); err != nil {
		_ = f.Close()
		return fmt.Errorf("set transaction file mode: %w", err)
	}
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		return fmt.Errorf("write folder temporary file: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync folder temporary file: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close folder temporary file: %w", err)
	}
	if w.afterTempWrite != nil {
		if err := w.afterTempWrite(); err != nil {
			remove = false // model a process crash after the durable temp write.
			return err
		}
	}
	if err := os.Rename(temp, target); err != nil {
		return fmt.Errorf("rename folder temporary file: %w", err)
	}
	remove = false
	return nil
}
