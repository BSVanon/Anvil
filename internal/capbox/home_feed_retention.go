package capbox

import (
	"encoding/json"
	"sort"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

type retainedHomePost struct {
	key      []byte
	post     storedPost
	incoming bool
	keep     bool
}

func (s *Store) applyHomeFeedPostRetention(fs *feedState, rec *record, post FeedPost,
	floor envelope.EgressFloor, seq uint64,
) (HomeApplyResult, error) {
	entries := make([]retainedHomePost, 0, rec.Feed.Posts+1)
	batch := new(leveldb.Batch)
	iter := s.db.NewIterator(util.BytesPrefix([]byte(prefixFeedPost+rec.ID+"/")), nil)
	for iter.Next() {
		var stored storedPost
		key := append([]byte(nil), iter.Key()...)
		if json.Unmarshal(iter.Value(), &stored) != nil {
			batch.Delete(key)
			continue
		}
		entries = append(entries, retainedHomePost{key: key, post: stored})
	}
	err := iter.Error()
	iter.Release()
	if err != nil {
		return HomeApplyResult{}, err
	}
	entries = append(entries, retainedHomePost{
		key: postKey(rec.ID, seq), incoming: true,
		post: storedPost{Time: post.Time, Body: post.Ciphertext, HomeFloor: homeFloorPointer(floor)},
	})
	sort.Slice(entries, func(i, j int) bool { return string(entries[i].key) < string(entries[j].key) })
	maxAge, maxPosts, maxBytes := fs.limits(rec.Feed)
	cutoff := s.now() - maxAge
	posts, bytes := 0, int64(0)
	for i := range entries {
		if entries[i].post.Time < cutoff {
			continue
		}
		entries[i].keep = true
		posts++
		bytes += int64(len(entries[i].post.Body))
	}
	for i := 0; i < len(entries) && (posts > maxPosts || bytes > maxBytes); i++ {
		if !entries[i].keep {
			continue
		}
		entries[i].keep = false
		posts--
		bytes -= int64(len(entries[i].post.Body))
	}
	incomingKept := false
	for i := range entries {
		if entries[i].incoming {
			incomingKept = entries[i].keep
			if entries[i].keep {
				raw, marshalErr := json.Marshal(entries[i].post)
				if marshalErr != nil {
					return HomeApplyResult{}, marshalErr
				}
				batch.Put(entries[i].key, raw)
			}
			continue
		}
		if !entries[i].keep {
			batch.Delete(entries[i].key)
		}
	}
	before := rec.Feed.Bytes
	rec.Feed.Posts, rec.Feed.Bytes = posts, bytes
	if seq > rec.Feed.LastSeq {
		rec.Feed.LastSeq = seq
	}
	recRaw, err := json.Marshal(rec)
	if err != nil {
		return HomeApplyResult{}, err
	}
	batch.Put(boxKey(rec.ID), recRaw)
	if err := s.commitFeedBatch(fs, batch, bytes-before, incomingKept); err != nil {
		return HomeApplyResult{}, err
	}
	if !incomingKept {
		// Older than everything the feed retains: applied but not stored, so
		// it is acknowledged and never forwarded as a first application.
		return HomeApplyResult{Outcome: HomeCopyNotKept, Floor: floor}, nil
	}
	fs.hub.notify(rec.ID)
	return HomeApplyResult{Outcome: HomeCopyStored, Floor: floor}, nil
}
