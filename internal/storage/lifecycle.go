package storage

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

const storageGCInterval = time.Minute

func (s *Store) runGC() {
	defer close(s.gcDone)
	ticker := time.NewTicker(storageGCInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			s.ExpireReservations()
			_, _ = s.ExpireObjects()
		case <-s.ctx.Done():
			return
		}
	}
}

// ExpireObjects deletes every expired record and the bytes no live record
// references. It is safe to call repeatedly.
func (s *Store) ExpireObjects() (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.opts.Now()
	iter := s.db.NewIterator(util.BytesPrefix([]byte(prefixObject)), nil)
	var expired []Object
	for iter.Next() {
		var obj Object
		if err := json.Unmarshal(iter.Value(), &obj); err != nil {
			iter.Release()
			return 0, fmt.Errorf("decode storage record: %w", err)
		}
		if obj.Expired(now) {
			expired = append(expired, obj)
		}
	}
	err := iter.Error()
	iter.Release()
	if err != nil {
		return 0, err
	}
	deleted := 0
	for _, obj := range expired {
		if obj.Takedown || s.advertising[obj.ID] {
			continue
		}
		if err := s.deleteLocked(obj); err != nil {
			return 0, err
		}
		s.emit(EventExpired, obj)
		deleted++
	}
	return deleted, nil
}

// Delete removes one object and its bytes when it is the final reference.
func (s *Store) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	obj, ok, err := s.getObject(id)
	if err != nil || !ok {
		return err
	}
	if s.advertising[id] {
		return nil
	}
	return s.deleteLocked(obj)
}

func (s *Store) deleteLocked(obj Object) error {
	refs := s.refs[obj.Hash]
	if refs <= 1 {
		if err := s.opts.Remove(s.objectPath(obj.Hash)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if obj.Takedown {
			if err := s.failTakedown(TakedownAfterUnlink); err != nil {
				return err
			}
		}
	}
	batch := new(leveldb.Batch)
	batch.Delete(objectKey(obj.ID))
	batch.Delete(hashKey(obj.Hash, obj.ID))
	batch.Delete(uploaderKey(obj.Uploader, obj.ID))
	if err := s.db.Write(batch, &opt.WriteOptions{Sync: true}); err != nil {
		return err
	}
	if s.objects > 0 {
		s.objects--
	}
	if refs <= 1 {
		delete(s.refs, obj.Hash)
		s.used -= obj.Size
	} else {
		s.refs[obj.Hash] = refs - 1
	}
	return nil
}

func (s *Store) getObject(id string) (Object, bool, error) {
	raw, err := s.db.Get(objectKey(id), nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return Object{}, false, nil
	}
	if err != nil {
		return Object{}, false, err
	}
	var obj Object
	if err := json.Unmarshal(raw, &obj); err != nil {
		return Object{}, false, err
	}
	return obj, true, nil
}

// cleanObjects removes interrupted-upload temps and content that has no
// metadata record. Accounting is intentionally rebuilt from records first.
func (s *Store) cleanObjects() error {
	entries, err := os.ReadDir(s.opts.Dir + string(os.PathSeparator) + objectsDirName)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".upload-") || s.refs[name] == 0 {
			if err := os.Remove(s.objectPath(name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}
