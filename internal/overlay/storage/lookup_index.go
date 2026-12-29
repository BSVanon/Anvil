package storage

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/BSVanon/Anvil/internal/fsutil"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

// MarkLookupIndexIncomplete records a notification failure in the output
// store. The daemon supplies a directory for the same marker when the output
// store shares the failing index database.
func (s *Storage) MarkLookupIndexIncomplete(topic, fallbackDir string) error {
	key := prefixIndexIncomplete + topic
	err := s.db.Put([]byte(key), nil, &opt.WriteOptions{Sync: true})
	if err == nil || fallbackDir == "" {
		return err
	}
	if fallbackErr := fsutil.WriteFileAtomic(filepath.Join(fallbackDir, key), nil, fsutil.WriteOptions{Perm: 0o600, UID: -1, GID: -1}); fallbackErr != nil {
		return errors.Join(err, fallbackErr)
	}
	return nil
}

func (s *Storage) LookupIndexIncomplete(topic, fallbackDir string) (bool, error) {
	key := prefixIndexIncomplete + topic
	marked, err := s.db.Has([]byte(key), nil)
	if err != nil || marked || fallbackDir == "" {
		return marked, err
	}
	_, err = os.Lstat(filepath.Join(fallbackDir, key))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}
