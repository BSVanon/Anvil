package capbox

import (
	"errors"
	"strconv"

	"github.com/syndtr/goleveldb/leveldb"
)

// The node's stored feed bytes: one counter, cb/ft, equal to the sum of every
// live feed record's byte counter. Every write that changes a feed's bytes
// (a post, a trim, an unpost, a delete) carries the new total in the same
// batch, under totalMu, so the two cannot drift apart. A post that would take
// the total past FeedOptions.MaxStoreBytes is refused.
const keyFeedTotal = "cb/ft"

func (s *Store) readFeedTotal() (int64, error) {
	raw, err := s.db.Get([]byte(keyFeedTotal), nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	total, err := strconv.ParseInt(string(raw), 10, 64)
	if err != nil || total < 0 {
		return 0, nil
	}
	return total, nil
}

// commitFeedBatch writes batch and moves the node total by delta, in one
// write. With enforce, a positive delta that would take the total past the
// node's cap is refused and nothing is written. Callers hold the owner lock.
func (s *Store) commitFeedBatch(fs *feedState, batch *leveldb.Batch, delta int64, enforce bool) error {
	fs.totalMu.Lock()
	defer fs.totalMu.Unlock()
	total, err := s.readFeedTotal()
	if err != nil {
		return err
	}
	next := total + delta
	if enforce && delta > 0 && next > fs.opts.MaxStoreBytes {
		return ErrFeedStoreFull
	}
	if next < 0 {
		next = 0
	}
	batch.Put([]byte(keyFeedTotal), []byte(strconv.FormatInt(next, 10)))
	return s.db.Write(batch, nil)
}

// FeedStoredBytes is the ciphertext bytes all feeds on this node hold now.
func (s *Store) FeedStoredBytes() (int64, error) {
	fs := s.feeds.Load()
	if fs == nil {
		return 0, ErrFeedsDisabled
	}
	fs.totalMu.Lock()
	defer fs.totalMu.Unlock()
	return s.readFeedTotal()
}
