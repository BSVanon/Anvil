package capbox

import (
	"errors"
	"strings"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// Deleting a feed is two steps, so an interruption cannot orphan keys:
//
//  1. One batch deletes the feed record and its owner index, writes a
//     tombstone (cb/fd/<feed> holding the owner) and takes the feed's bytes
//     off the node total. From that batch on the feed is refused like an
//     unknown one.
//  2. Members, secret index keys and posts are removed in batches, then the
//     tombstone goes last.
//
// An interrupted delete is finished by the owner's retried delete or by the
// trim sweep (TrimFeeds), which finds the tombstone.
const prefixFeedTombstone = "cb/fd/"

func tombstoneKey(feed string) []byte { return []byte(prefixFeedTombstone + feed) }

// DeleteFeed removes a feed with its members, secrets and posts. A reader on
// it is refused at once.
func (s *Store) DeleteFeed(owner, id string) error {
	fs := s.feeds.Load()
	if fs == nil {
		return ErrFeedsDisabled
	}
	lock := s.ownerLock(owner)
	lock.Lock()
	defer lock.Unlock()
	rec, err := s.ownedFeed(owner, id)
	if errors.Is(err, ErrNotFound) && validOwner(owner) && validID(id) {
		// A retry of a delete that stopped after step 1 finishes it.
		if raw, gerr := s.db.Get(tombstoneKey(id), nil); gerr == nil && string(raw) == owner {
			return s.finishDelete(id)
		}
	}
	if err != nil {
		return err
	}
	batch := new(leveldb.Batch)
	batch.Delete(boxKey(rec.ID))
	batch.Delete(ownerKey(rec.Owner, rec.ID))
	batch.Delete(suspendBoxKey(rec.ID))
	batch.Put(tombstoneKey(id), []byte(owner))
	version := rec.HomeVersion + 1
	floor := mergeStoredHomeFloor(storedHomeFloor(rec.HomeFloor), s.currentHomeFloor(owner))
	if err := putHomeDelete(batch, homeDeleteRecord{Owner: owner, ID: id, Kind: KindFeed, Version: version,
		CreatedAt: rec.CreatedAt, HomeFloor: homeFloorPointer(floor)}); err != nil {
		return err
	}
	if err := s.commitFeedBatch(fs, batch, -rec.Feed.Bytes, false); err != nil {
		return err
	}
	s.emitHomeDelete(owner, id, KindFeed, version, rec.CreatedAt, floor)
	fs.hub.notify(id)
	if s.testAfterFeedDeleteMark != nil {
		if err := s.testAfterFeedDeleteMark(); err != nil {
			return err
		}
	}
	return s.finishDelete(id)
}

// finishDelete is step 2. Callers hold the owner lock.
func (s *Store) finishDelete(id string) error {
	if s.testFinishDeleteError != nil {
		if err := s.testFinishDeleteError(id); err != nil {
			return err
		}
	}
	for _, prefix := range []string{
		prefixFeedMember + id + "/", prefixFeedIndex + id + "/", prefixFeedPost + id + "/", prefixHomePostDelete + id + "/",
	} {
		if err := s.purgePrefix([]byte(prefix)); err != nil {
			return err
		}
	}
	return s.db.Delete(tombstoneKey(id), nil)
}

// finishInterruptedDeletes completes every delete that stopped after step 1.
// One that fails does not stop the others; the first error is returned.
func (s *Store) finishInterruptedDeletes() error {
	type pending struct{ id, owner string }
	var todo []pending
	iter := s.db.NewIterator(util.BytesPrefix([]byte(prefixFeedTombstone)), nil)
	for iter.Next() {
		todo = append(todo, pending{
			id:    strings.TrimPrefix(string(iter.Key()), prefixFeedTombstone),
			owner: string(iter.Value()),
		})
	}
	err := iter.Error()
	iter.Release()
	if err != nil {
		return err
	}
	var first error
	for _, p := range todo {
		if err := s.finishOne(p.id, p.owner); err != nil {
			if first == nil {
				first = err
			}
		}
	}
	return first
}

func (s *Store) finishOne(id, owner string) error {
	lock := s.ownerLock(owner)
	lock.Lock()
	defer lock.Unlock()
	return s.finishDelete(id)
}

func (s *Store) purgePrefix(prefix []byte) error {
	for {
		iter := s.db.NewIterator(util.BytesPrefix(prefix), nil)
		batch := new(leveldb.Batch)
		for iter.Next() && batch.Len() < feedPurgeBatch {
			batch.Delete(append([]byte(nil), iter.Key()...))
		}
		err := iter.Error()
		iter.Release()
		if err != nil {
			return err
		}
		if batch.Len() == 0 {
			return nil
		}
		if err := s.db.Write(batch, nil); err != nil {
			return err
		}
	}
}
