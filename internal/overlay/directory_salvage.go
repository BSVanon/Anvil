package overlay

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/BSVanon/Anvil/internal/fsutil"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

const directorySalvageMarker = "salvage-pending"

func markDirectorySalvage(path string) error {
	return fsutil.WriteFileAtomic(filepath.Join(path, directorySalvageMarker), nil,
		fsutil.WriteOptions{Perm: 0600, UID: -1, GID: -1})
}

func finishDirectorySalvage(path string, db *leveldb.DB) error {
	marker := filepath.Join(path, directorySalvageMarker)
	if _, err := os.Stat(marker); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if err := db.Delete([]byte(MessageBoxRecipientIndexMarker), &opt.WriteOptions{Sync: true}); err != nil {
		return err
	}
	if err := os.Remove(marker); err != nil {
		return err
	}
	return fsutil.SyncDir(path)
}
