package capbox

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// limits are the retention a feed is held to: the lower of what it stored at
// creation and what the node's settings allow now, so lowering a setting
// reaches feeds that already exist.
func (fs *feedState) limits(m *feedMeta) (maxAge int64, maxPosts int, maxBytes int64) {
	maxAge, maxPosts, maxBytes = m.MaxAgeSeconds, m.MaxPosts, m.MaxBytes
	if fs.opts.MaxPostAgeSeconds < maxAge {
		maxAge = fs.opts.MaxPostAgeSeconds
	}
	if fs.opts.MaxPostsPerFeed < maxPosts {
		maxPosts = fs.opts.MaxPostsPerFeed
	}
	if fs.opts.MaxBytesPerFeed < maxBytes {
		maxBytes = fs.opts.MaxBytesPerFeed
	}
	return maxAge, maxPosts, maxBytes
}

// trimInto adds to batch the deletes that bring the feed within its
// retention, leaving room for one incoming post of incoming bytes (0 for a
// plain trim), and updates rec's counters. It removes posts older than the
// feed's max age, then the oldest posts while the count or bytes are over. A
// damaged post is removed too, and then the counters are recounted from the
// posts that remain, so they stay exact. Callers hold the owner lock and
// write rec and batch together, through commitFeedBatch.
func (s *Store) trimInto(fs *feedState, batch *leveldb.Batch, rec *record, nowUnix, incoming int64) error {
	meta := rec.Feed
	maxAge, maxPosts, maxBytes := fs.limits(meta)
	incomingPosts := 0
	if incoming > 0 {
		incomingPosts = 1
	}
	cutoff := nowUnix - maxAge
	deleted := map[string]bool{}
	damaged := false
	iter := s.db.NewIterator(util.BytesPrefix([]byte(prefixFeedPost+rec.ID+"/")), nil)
	for iter.Next() {
		var p storedPost
		bad := json.Unmarshal(iter.Value(), &p) != nil
		over := meta.Posts+incomingPosts > maxPosts || meta.Bytes+incoming > maxBytes
		if !bad && p.Time >= cutoff && !over {
			break
		}
		key := append([]byte(nil), iter.Key()...)
		batch.Delete(key)
		deleted[string(key)] = true
		meta.Posts--
		if bad {
			damaged = true
		} else {
			meta.Bytes -= int64(len(p.Body))
		}
		if meta.Posts < 0 {
			meta.Posts = 0
		}
		if meta.Bytes < 0 {
			meta.Bytes = 0
		}
	}
	err := iter.Error()
	iter.Release()
	if err != nil {
		return err
	}
	if damaged {
		return s.recount(rec, deleted)
	}
	return nil
}

// recount sets rec's counters from the readable posts that are not in
// skip.
func (s *Store) recount(rec *record, skip map[string]bool) error {
	posts, bytes := 0, int64(0)
	iter := s.db.NewIterator(util.BytesPrefix([]byte(prefixFeedPost+rec.ID+"/")), nil)
	defer iter.Release()
	for iter.Next() {
		if skip[string(iter.Key())] {
			continue
		}
		var p storedPost
		if json.Unmarshal(iter.Value(), &p) != nil {
			continue
		}
		posts++
		bytes += int64(len(p.Body))
	}
	rec.Feed.Posts, rec.Feed.Bytes = posts, bytes
	return iter.Error()
}

// TrimFeeds applies every feed's retention now, so a feed that has stopped
// receiving posts still lets go of expired ciphertext, and finishes any feed
// delete that was interrupted. It returns the number of feeds it changed.
func (s *Store) TrimFeeds() (int, error) {
	if s.feeds.Load() == nil {
		return 0, nil
	}
	// A delete that cannot finish is reported after the age sweep, not instead of it.
	finishErr := s.finishInterruptedDeletes()
	iter := s.db.NewIterator(util.BytesPrefix([]byte(prefixBox)), nil)
	var ids []string
	for iter.Next() {
		ids = append(ids, strings.TrimPrefix(string(iter.Key()), prefixBox))
	}
	err := iter.Error()
	iter.Release()
	if err != nil {
		return 0, errors.Join(finishErr, err)
	}
	changed := 0
	for _, id := range ids {
		rec, ok, err := s.getRecord(id)
		if err != nil || !ok || rec.Kind != KindFeed || rec.Feed == nil {
			continue
		}
		n, err := s.trimFeed(rec.Owner, id)
		if err != nil {
			return changed, errors.Join(finishErr, err)
		}
		changed += n
	}
	return changed, finishErr
}

func (s *Store) trimFeed(owner, id string) (int, error) {
	fs := s.feeds.Load()
	if fs == nil {
		return 0, nil
	}
	lock := s.ownerLock(owner)
	lock.Lock()
	defer lock.Unlock()
	rec, err := s.ownedFeed(owner, id)
	if errors.Is(err, ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	posts, bytes := rec.Feed.Posts, rec.Feed.Bytes
	batch := new(leveldb.Batch)
	if err := s.trimInto(fs, batch, rec, s.now(), 0); err != nil {
		return 0, err
	}
	if err := s.pruneHomeFeedDeletes(batch, rec, s.now()); err != nil {
		return 0, err
	}
	// A feed whose counters were already at zero still applies its deletes.
	if batch.Len() == 0 && rec.Feed.Posts == posts && rec.Feed.Bytes == bytes {
		return 0, nil
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return 0, err
	}
	batch.Put(boxKey(rec.ID), raw)
	if err := s.commitFeedBatch(fs, batch, rec.Feed.Bytes-bytes, false); err != nil {
		return 0, err
	}
	return 1, nil
}
