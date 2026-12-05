package capbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

const prefixHomePostDelete = "cb/hpd/"

type homePostDelete struct {
	Owner     string           `json:"owner"`
	Feed      string           `json:"feed"`
	PostID    string           `json:"postId"`
	DeletedAt int64            `json:"deletedAt"`
	HomeFloor *homeEgressFloor `json:"homeFloor,omitempty"`
}

func homePostDeleteKey(feed, postID string) []byte {
	return []byte(prefixHomePostDelete + feed + "/" + postID)
}

// ForEachHomeFeedCopy streams current posts and durable owner deletions.
func (s *Store) ForEachHomeFeedCopy(owner string, fn func(HomeFeedCopy) error) error {
	if !validOwner(owner) || fn == nil {
		return ErrInvalidOwner
	}
	records, err := s.ownerRecords(owner)
	if err != nil {
		return err
	}
	for _, rec := range records {
		if rec.Kind != KindFeed || rec.Feed == nil {
			continue
		}
		posts := s.db.NewIterator(util.BytesPrefix([]byte(prefixFeedPost+rec.ID+"/")), nil)
		for posts.Next() {
			var stored storedPost
			if json.Unmarshal(posts.Value(), &stored) != nil {
				continue
			}
			seq := postSeqFromKey(posts.Key())
			post := FeedPost{ID: fmt.Sprintf("%016x", seq), Time: stored.Time, Ciphertext: stored.Body}
			if err := fn(HomeFeedCopy{Owner: owner, Feed: rec.ID, Post: &post,
				EgressFloor: storedHomeFloor(stored.HomeFloor)}); err != nil {
				posts.Release()
				return err
			}
		}
		if err := posts.Error(); err != nil {
			posts.Release()
			return err
		}
		posts.Release()
		deleted := s.db.NewIterator(util.BytesPrefix([]byte(prefixHomePostDelete+rec.ID+"/")), nil)
		for deleted.Next() {
			var tomb homePostDelete
			if json.Unmarshal(deleted.Value(), &tomb) != nil || tomb.Owner != owner {
				continue
			}
			if err := fn(HomeFeedCopy{Owner: owner, Feed: rec.ID, DeletedID: tomb.PostID, DeletedAt: tomb.DeletedAt,
				EgressFloor: storedHomeFloor(tomb.HomeFloor)}); err != nil {
				deleted.Release()
				return err
			}
		}
		if err := deleted.Error(); err != nil {
			deleted.Release()
			return err
		}
		deleted.Release()
	}
	return nil
}

func postSeqFromKey(key []byte) uint64 {
	if len(key) < 16 {
		return 0
	}
	seq, _ := strconv.ParseUint(string(key[len(key)-16:]), 16, 64)
	return seq
}

func (s *Store) pruneHomeFeedDeletes(batch *leveldb.Batch, rec *record, now int64) error {
	cutoff := now - rec.Feed.MaxAgeSeconds
	iter := s.db.NewIterator(util.BytesPrefix([]byte(prefixHomePostDelete+rec.ID+"/")), nil)
	defer iter.Release()
	for iter.Next() {
		var tomb homePostDelete
		if json.Unmarshal(iter.Value(), &tomb) != nil || tomb.DeletedAt <= cutoff {
			batch.Delete(append([]byte(nil), iter.Key()...))
		}
	}
	return iter.Error()
}

// ApplyHomeFeedCopy applies one post or delete after gossip authenticates the
// named-home route. It enforces this home's normal feed quotas. A post that
// retention trims on arrival counts as applied; ApplyHomeFeedCopyResult tells
// it apart from first storage.
func (s *Store) ApplyHomeFeedCopy(copy HomeFeedCopy) (bool, error) {
	result, err := s.ApplyHomeFeedCopyResult(copy)
	return result.Outcome != HomeCopyUnchanged, err
}

// ApplyHomeFeedCopyResult is ApplyHomeFeedCopy with the distinct outcome:
// stored, not kept (trimmed on arrival), or unchanged (already present).
func (s *Store) ApplyHomeFeedCopyResult(copy HomeFeedCopy) (HomeApplyResult, error) {
	if !validOwner(copy.Owner) || !validID(copy.Feed) || (copy.Post == nil) == (copy.DeletedID == "") ||
		!validStoredHomeFloor(copy.EgressFloor) {
		return HomeApplyResult{}, ErrInvalidOption
	}
	fs := s.feeds.Load()
	if fs == nil {
		return HomeApplyResult{}, ErrFeedsDisabled
	}
	lock := s.ownerLock(copy.Owner)
	lock.Lock()
	defer lock.Unlock()
	rec, err := s.ownedFeed(copy.Owner, copy.Feed)
	if err != nil {
		return HomeApplyResult{}, err
	}
	if copy.Post != nil {
		return s.applyHomeFeedPost(fs, rec, *copy.Post, copy.EgressFloor)
	}
	return s.applyHomeFeedDelete(fs, rec, copy.DeletedID, copy.DeletedAt, copy.EgressFloor)
}

func (s *Store) applyHomeFeedPost(fs *feedState, rec *record, post FeedPost,
	copyFloor homeEgressFloor,
) (HomeApplyResult, error) {
	seqAfter, ok := SeqAfter(post.ID)
	if !ok || post.Time <= 0 || validPostBody([]byte(post.Ciphertext), fs.opts.MaxPostBytes) != nil {
		return HomeApplyResult{}, ErrInvalidOption
	}
	if tomb, exists, err := s.mergeHomePostDeleteFloor(homePostDeleteKey(rec.ID, post.ID), copyFloor); err != nil {
		return HomeApplyResult{}, err
	} else if exists {
		return HomeApplyResult{Floor: storedHomeFloor(tomb.HomeFloor)}, nil
	}
	key := postKey(rec.ID, seqAfter-1)
	if raw, err := s.db.Get(key, nil); err == nil {
		var stored storedPost
		if json.Unmarshal(raw, &stored) == nil && stored.Time == post.Time && stored.Body == post.Ciphertext {
			if err := s.mergeStoredPostFloor(key, &stored, copyFloor); err != nil {
				return HomeApplyResult{}, err
			}
			return HomeApplyResult{Floor: storedHomeFloor(stored.HomeFloor)}, nil
		}
		return HomeApplyResult{}, ErrInvalidOption
	} else if !errors.Is(err, leveldb.ErrNotFound) {
		return HomeApplyResult{}, err
	}
	return s.applyHomeFeedPostRetention(fs, rec, post, copyFloor, seqAfter-1)
}

func (s *Store) applyHomeFeedDelete(fs *feedState, rec *record, postID string, deletedAt int64,
	copyFloor homeEgressFloor,
) (HomeApplyResult, error) {
	seqAfter, ok := SeqAfter(postID)
	if !ok || deletedAt <= 0 {
		return HomeApplyResult{}, ErrInvalidOption
	}
	tombKey := homePostDeleteKey(rec.ID, postID)
	if tomb, exists, err := s.mergeHomePostDeleteFloor(tombKey, copyFloor); err != nil {
		return HomeApplyResult{}, err
	} else if exists {
		return HomeApplyResult{Floor: storedHomeFloor(tomb.HomeFloor)}, nil
	}
	before := rec.Feed.Bytes
	batch := new(leveldb.Batch)
	key := postKey(rec.ID, seqAfter-1)
	if raw, err := s.db.Get(key, nil); err == nil {
		var stored storedPost
		if json.Unmarshal(raw, &stored) == nil {
			copyFloor = mergeStoredHomeFloor(copyFloor, storedHomeFloor(stored.HomeFloor))
			rec.Feed.Posts--
			rec.Feed.Bytes -= int64(len(stored.Body))
			if rec.Feed.Posts < 0 {
				rec.Feed.Posts = 0
			}
			if rec.Feed.Bytes < 0 {
				rec.Feed.Bytes = 0
			}
		}
		batch.Delete(key)
	} else if !errors.Is(err, leveldb.ErrNotFound) {
		return HomeApplyResult{}, err
	}
	tomb := homePostDelete{Owner: rec.Owner, Feed: rec.ID, PostID: postID, DeletedAt: deletedAt,
		HomeFloor: homeFloorPointer(copyFloor)}
	raw, err := json.Marshal(tomb)
	if err != nil {
		return HomeApplyResult{}, err
	}
	recRaw, err := json.Marshal(rec)
	if err != nil {
		return HomeApplyResult{}, err
	}
	batch.Put(tombKey, raw)
	batch.Put(boxKey(rec.ID), recRaw)
	if err := s.commitFeedBatch(fs, batch, rec.Feed.Bytes-before, false); err != nil {
		return HomeApplyResult{}, err
	}
	fs.hub.notify(rec.ID)
	return HomeApplyResult{Outcome: HomeCopyStored, Floor: copyFloor}, nil
}
