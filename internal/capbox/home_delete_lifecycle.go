package capbox

import (
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

const (
	prefixHomeDeleteRetired = "cb/hrr/"
	// prefixHomeDeleteHorizon holds one value per owner: the latest creation
	// time among the retired entries the bounded list has dropped.
	prefixHomeDeleteHorizon = "cb/hrh/"
)

type retiredHomeDelete struct {
	ID        string `json:"id"`
	Version   uint64 `json:"version"`
	CreatedAt int64  `json:"createdAt,omitempty"`
}

// retiredHomeDeleteHorizon is the owner's durable low-water mark, raised when
// the retired list drops entries (raiseRetiredHorizon).
func (s *Store) retiredHomeDeleteHorizon(owner string) (int64, error) {
	raw, err := s.db.Get([]byte(prefixHomeDeleteHorizon+owner), nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	horizon, err := strconv.ParseInt(string(raw), 10, 64)
	if err != nil {
		return 0, ErrInvalidOption
	}
	return horizon, nil
}

// belowRetiredHorizon reports whether a live snapshot of a box this home does
// not hold was created at or before the owner's horizon: its deletion was
// retired and dropped from the bounded list, so it is a deleted box coming
// back and is refused. Delete markers and snapshots without a creation time
// are never judged by it.
func (s *Store) belowRetiredHorizon(copy HomeSetupCopy) (bool, error) {
	if copy.Deleted || copy.CreatedAt <= 0 {
		return false, nil
	}
	horizon, err := s.retiredHomeDeleteHorizon(copy.Owner)
	if err != nil {
		return false, err
	}
	return copy.CreatedAt <= horizon, nil
}

// raiseRetiredHorizon puts the owner's horizon at the latest creation time
// among dropped, when that is higher than the stored one.
func (s *Store) raiseRetiredHorizon(batch *leveldb.Batch, owner string, dropped []retiredHomeDelete) error {
	horizon, err := s.retiredHomeDeleteHorizon(owner)
	if err != nil {
		return err
	}
	raised := false
	for _, entry := range dropped {
		if entry.CreatedAt > horizon {
			horizon, raised = entry.CreatedAt, true
		}
	}
	if raised {
		batch.Put([]byte(prefixHomeDeleteHorizon+owner), []byte(strconv.FormatInt(horizon, 10)))
	}
	return nil
}

func (s *Store) countPendingHomeDeletes(owner, kind string) (int, error) {
	iter := s.db.NewIterator(util.BytesPrefix([]byte(prefixHomeDelete+owner+"/")), nil)
	defer iter.Release()
	count := 0
	for iter.Next() {
		var deleted homeDeleteRecord
		if json.Unmarshal(iter.Value(), &deleted) == nil && deleted.Owner == owner && deleted.Kind == kind &&
			len(deleted.PendingHomes) > 0 {
			count++
		}
	}
	return count, iter.Error()
}

func (s *Store) ReconcileHomeSetupDeletes(owner string, homes, excluded []string) error {
	iter := s.db.NewIterator(util.BytesPrefix([]byte(prefixHomeDelete+owner+"/")), nil)
	var ids []string
	for iter.Next() {
		var deleted homeDeleteRecord
		if json.Unmarshal(iter.Value(), &deleted) == nil && deleted.Owner == owner {
			ids = append(ids, deleted.ID)
		}
	}
	err := iter.Error()
	iter.Release()
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := s.SetHomeSetupDeleteHomes(owner, id, homes, excluded); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) SetHomeSetupDeleteHomes(owner, id string, homes, excluded []string) error {
	s.homeDeleteMu.Lock()
	defer s.homeDeleteMu.Unlock()
	deleted, ok, err := s.homeDelete(owner, id)
	if err != nil || !ok {
		return err
	}
	acknowledged := make(map[string]struct{}, len(deleted.AcknowledgedHomes)+len(excluded))
	for _, home := range deleted.AcknowledgedHomes {
		acknowledged[strings.ToLower(home)] = struct{}{}
	}
	for _, home := range excluded {
		home = strings.ToLower(home)
		acknowledged[home] = struct{}{}
		deleted.AcknowledgedHomes = appendUniqueHome(deleted.AcknowledgedHomes, home)
	}
	deleted.PendingHomes = deleted.PendingHomes[:0]
	for _, home := range homes {
		home = strings.ToLower(home)
		if _, done := acknowledged[home]; !done {
			deleted.PendingHomes = appendUniqueHome(deleted.PendingHomes, home)
		}
	}
	return s.storeOrRetireHomeDelete(deleted)
}

func (s *Store) AcknowledgeHomeSetupDelete(owner, id, peer string, homes, excluded []string) error {
	s.homeDeleteMu.Lock()
	defer s.homeDeleteMu.Unlock()
	deleted, ok, err := s.homeDelete(owner, id)
	if err != nil || !ok {
		return err
	}
	deleted.AcknowledgedHomes = appendUniqueHome(deleted.AcknowledgedHomes, strings.ToLower(peer))
	for _, home := range excluded {
		deleted.AcknowledgedHomes = appendUniqueHome(deleted.AcknowledgedHomes, strings.ToLower(home))
	}
	acknowledged := make(map[string]struct{}, len(deleted.AcknowledgedHomes))
	for _, home := range deleted.AcknowledgedHomes {
		acknowledged[home] = struct{}{}
	}
	deleted.PendingHomes = deleted.PendingHomes[:0]
	for _, home := range homes {
		home = strings.ToLower(home)
		if _, done := acknowledged[home]; !done {
			deleted.PendingHomes = appendUniqueHome(deleted.PendingHomes, home)
		}
	}
	return s.storeOrRetireHomeDelete(deleted)
}

func appendUniqueHome(homes []string, home string) []string {
	if home == "" {
		return homes
	}
	for _, existing := range homes {
		if existing == home {
			return homes
		}
	}
	return append(homes, home)
}

func (s *Store) storeOrRetireHomeDelete(deleted homeDeleteRecord) error {
	sort.Strings(deleted.PendingHomes)
	sort.Strings(deleted.AcknowledgedHomes)
	if len(deleted.PendingHomes) > 0 {
		batch := new(leveldb.Batch)
		if err := putHomeDelete(batch, deleted); err != nil {
			return err
		}
		return s.db.Write(batch, nil)
	}
	return s.retireHomeDelete(deleted)
}

func (s *Store) retiredHomeDeleteVersion(owner, id string) (uint64, error) {
	raw, err := s.db.Get([]byte(prefixHomeDeleteRetired+owner), nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var retired []retiredHomeDelete
	if json.Unmarshal(raw, &retired) != nil {
		return 0, ErrInvalidOption
	}
	for _, entry := range retired {
		if entry.ID == id {
			return entry.Version, nil
		}
	}
	return 0, nil
}

func (s *Store) retireHomeDelete(deleted homeDeleteRecord) error {
	key := []byte(prefixHomeDeleteRetired + deleted.Owner)
	var retired []retiredHomeDelete
	if raw, err := s.db.Get(key, nil); err == nil {
		_ = json.Unmarshal(raw, &retired)
	} else if !errors.Is(err, leveldb.ErrNotFound) {
		return err
	}
	next := retired[:0]
	for _, entry := range retired {
		if entry.ID != deleted.ID {
			next = append(next, entry)
		}
	}
	next = append(next, retiredHomeDelete{ID: deleted.ID, Version: deleted.Version, CreatedAt: deleted.CreatedAt})
	batch := new(leveldb.Batch)
	limit := s.opts.MaxBoxesPerOwner
	if fs := s.feeds.Load(); fs != nil {
		limit += fs.opts.MaxFeedsPerOwner
	}
	if limit < 1 {
		limit = 1
	}
	if len(next) > limit {
		if err := s.raiseRetiredHorizon(batch, deleted.Owner, next[:len(next)-limit]); err != nil {
			return err
		}
		next = append([]retiredHomeDelete(nil), next[len(next)-limit:]...)
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	batch.Delete(homeDeleteKey(deleted.Owner, deleted.ID))
	batch.Put(key, raw)
	return s.db.Write(batch, nil)
}
