package capbox

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// FeedPost is one stored post as a reader or the owner sees it. The
// ciphertext is returned exactly as posted.
type FeedPost struct {
	ID         string `json:"id"`
	Time       int64  `json:"time"`
	Ciphertext string `json:"ciphertext"`
}

// storedPost is the stored form of a post.
type storedPost struct {
	Time      int64            `json:"t"`
	Body      string           `json:"c"`
	HomeFloor *homeEgressFloor `json:"homeFloor,omitempty"`
}

func postKey(feed string, seq uint64) []byte {
	return []byte(fmt.Sprintf("%s%s/%016x", prefixFeedPost, feed, seq))
}

// Post sequences order every feed read, so they keep two properties: within a
// home they strictly increase in posting order, and a post made at time T has
// a sequence at or above SeqSince(T). A sequence starts at the nanosecond
// clock (or the home's last sequence plus one), then its low postSeqHomeBits
// bits are replaced by a random per-home component chosen when the store
// opens, rounding up when that would move it below the start. Two homes
// accepting a post at the same clock reading therefore mint different IDs,
// and IDs stay 16 hex digits, so the key order is the numeric order.
const postSeqHomeBits = 24

func newPostSeqSalt() (uint64, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return 0, fmt.Errorf("post sequence salt: %w", err)
	}
	return binary.BigEndian.Uint64(raw[:]) & (1<<postSeqHomeBits - 1), nil
}

// nextPostSeq is the sequence for a post accepted now; see postSeqHomeBits.
func (s *Store) nextPostSeq(unixNano int64, lastSeq uint64) uint64 {
	const mask = uint64(1<<postSeqHomeBits - 1)
	base := uint64(unixNano)
	if base <= lastSeq {
		base = lastSeq + 1
	}
	seq := base&^mask | s.postSeqSalt
	if seq < base {
		seq += mask + 1
	}
	return seq
}

// SeqSince is the first post sequence a "since" time (unix seconds) can
// match: sequences start at the nanosecond clock, so no post made at or after
// the time has a smaller one.
func SeqSince(unix int64) uint64 {
	if unix <= 0 {
		return 0
	}
	const maxSeconds = int64(^uint64(0)>>1) / 1_000_000_000
	if unix > maxSeconds {
		return ^uint64(0)
	}
	return uint64(unix) * 1_000_000_000
}

// SeqAfter parses a post ID and returns the sequence after it. ok is false
// for anything that is not a post ID.
func SeqAfter(postID string) (uint64, bool) {
	if len(postID) != 16 || strings.ToLower(postID) != postID {
		return 0, false
	}
	if _, err := hex.DecodeString(postID); err != nil {
		return 0, false
	}
	seq, err := strconv.ParseUint(postID, 16, 64)
	if err != nil || seq == ^uint64(0) {
		return 0, false
	}
	return seq + 1, true
}

// PostToFeed stores ciphertext in the owner's feed, trims the feed to its
// retention, and wakes the readers waiting on it. A post that would take the
// node's stored feed bytes past FeedOptions.MaxStoreBytes is refused with
// ErrFeedStoreFull. The body is never read
// beyond its size and UTF-8 check.
func (s *Store) PostToFeed(owner, feed string, body []byte) (FeedPost, error) {
	fs := s.feeds.Load()
	if fs == nil {
		return FeedPost{}, ErrFeedsDisabled
	}
	if err := validPostBody(body, fs.opts.MaxPostBytes); err != nil {
		return FeedPost{}, err
	}
	lock := s.ownerLock(owner)
	lock.Lock()
	defer lock.Unlock()
	rec, err := s.ownedFeedActive(owner, feed)
	if err != nil {
		return FeedPost{}, err
	}
	size := int64(len(body))
	if _, _, maxBytes := fs.limits(rec.Feed); size > maxBytes {
		return FeedPost{}, ErrBodyTooLarge
	}
	bytesBefore := rec.Feed.Bytes
	clock := s.opts.Now()
	seq := s.nextPostSeq(clock.UnixNano(), rec.Feed.LastSeq)
	batch := new(leveldb.Batch)
	if err := s.trimInto(fs, batch, rec, clock.Unix(), size); err != nil {
		return FeedPost{}, err
	}
	post := FeedPost{ID: fmt.Sprintf("%016x", seq), Time: clock.Unix(), Ciphertext: string(body)}
	floor := s.currentHomeFloor(owner)
	raw, err := json.Marshal(storedPost{Time: post.Time, Body: post.Ciphertext, HomeFloor: homeFloorPointer(floor)})
	if err != nil {
		return FeedPost{}, err
	}
	batch.Put(postKey(feed, seq), raw)
	rec.Feed.LastSeq = seq
	rec.Feed.Posts++
	rec.Feed.Bytes += size
	recRaw, err := json.Marshal(rec)
	if err != nil {
		return FeedPost{}, err
	}
	batch.Put(boxKey(rec.ID), recRaw)
	// The node total moves in the same batch; a post that would pass the
	// node's cap is refused here, with the trim in the same batch dropped.
	if err := s.commitFeedBatch(fs, batch, rec.Feed.Bytes-bytesBefore, true); err != nil {
		return FeedPost{}, err
	}
	fs.hub.notify(feed)
	copy := HomeFeedCopy{Owner: owner, Feed: feed, Post: &post, EgressFloor: floor}
	s.emitHome(HomeEvent{Owner: owner, Feed: &copy})
	return post, nil
}

// FeedPosts returns the posts of feed with a sequence of at least from,
// oldest first, bounded by the node's page limits (one post at least, so a
// large post is never stuck). Posts older than the feed's max age are not
// returned even before they are trimmed. more reports that posts remain
// beyond the page.
func (s *Store) FeedPosts(id string, from uint64) (posts []FeedPost, more bool, err error) {
	fs := s.feeds.Load()
	if fs == nil {
		return nil, false, ErrFeedsDisabled
	}
	rec, ok, err := s.getRecord(id)
	if err != nil {
		return nil, false, err
	}
	if !ok || rec.Kind != KindFeed || rec.Feed == nil {
		return nil, false, ErrNotFound
	}
	cutoff := s.now() - rec.Feed.MaxAgeSeconds
	prefix := []byte(prefixFeedPost + id + "/")
	r := util.BytesPrefix(prefix)
	if start := postKey(id, from); string(start) > string(r.Start) {
		r.Start = start
	}
	iter := s.db.NewIterator(r, nil)
	defer iter.Release()
	pageBytes := 0
	for iter.Next() {
		var p storedPost
		if json.Unmarshal(iter.Value(), &p) != nil || p.Time < cutoff {
			continue
		}
		if len(posts) >= fs.opts.ReadPageMaxPosts || (len(posts) > 0 && pageBytes+len(p.Body) > fs.opts.ReadPageMaxBytes) {
			return posts, true, nil
		}
		pageBytes += len(p.Body)
		posts = append(posts, FeedPost{ID: strings.TrimPrefix(string(iter.Key()), string(prefix)), Time: p.Time, Ciphertext: p.Body})
	}
	return posts, false, iter.Error()
}

// OwnerFeedPosts is FeedPosts for the feed's owner.
func (s *Store) OwnerFeedPosts(owner, id string, from uint64) ([]FeedPost, bool, error) {
	if s.feeds.Load() == nil {
		return nil, false, ErrFeedsDisabled
	}
	if _, err := s.ownedFeed(owner, id); err != nil {
		return nil, false, err
	}
	return s.FeedPosts(id, from)
}

// DeleteFeedPost removes one post from the owner's feed.
func (s *Store) DeleteFeedPost(owner, id, postID string) error {
	fs := s.feeds.Load()
	if fs == nil {
		return ErrFeedsDisabled
	}
	seq, ok := SeqAfter(postID)
	if !ok {
		return ErrNotFound
	}
	lock := s.ownerLock(owner)
	lock.Lock()
	defer lock.Unlock()
	rec, err := s.ownedFeed(owner, id)
	if err != nil {
		return err
	}
	key := postKey(id, seq-1)
	raw, err := s.db.Get(key, nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	bytesBefore := rec.Feed.Bytes
	var p storedPost
	if json.Unmarshal(raw, &p) != nil {
		// A damaged post has no readable size: recount without it.
		if err := s.recount(rec, map[string]bool{string(key): true}); err != nil {
			return err
		}
	} else {
		rec.Feed.Posts--
		rec.Feed.Bytes -= int64(len(p.Body))
		if rec.Feed.Posts < 0 {
			rec.Feed.Posts = 0
		}
		if rec.Feed.Bytes < 0 {
			rec.Feed.Bytes = 0
		}
	}
	recRaw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	batch := new(leveldb.Batch)
	batch.Delete(key)
	deletedAt := s.now()
	floor := mergeStoredHomeFloor(storedHomeFloor(p.HomeFloor), s.currentHomeFloor(owner))
	tomb := homePostDelete{Owner: owner, Feed: id, PostID: postID, DeletedAt: deletedAt,
		HomeFloor: homeFloorPointer(floor)}
	tombRaw, err := json.Marshal(tomb)
	if err != nil {
		return err
	}
	batch.Put(homePostDeleteKey(id, postID), tombRaw)
	batch.Put(boxKey(rec.ID), recRaw)
	if err := s.commitFeedBatch(fs, batch, rec.Feed.Bytes-bytesBefore, false); err != nil {
		return err
	}
	copy := HomeFeedCopy{Owner: owner, Feed: id, DeletedID: postID, DeletedAt: deletedAt, EgressFloor: floor}
	s.emitHome(HomeEvent{Owner: owner, Feed: &copy})
	return nil
}
