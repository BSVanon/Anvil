package envelope

import (
	"errors"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// DefaultMaxTopicBytes is the longest topic IngestFrom takes when
// envelopes.max_topic_bytes is unset. A topic is the key of every index entry
// of its envelope, and a public envelope writes one entry per ':' in it, each
// holding the whole topic, so what an envelope writes grows with the square of
// its topic. Topic names are short identifiers; 256 bytes is far above them.
const DefaultMaxTopicBytes = 256

// ErrTopicTooLong is returned by IngestFrom for a topic over the bound. Callers
// answer with their usual fixed refusal.
var ErrTopicTooLong = errors.New("envelope topic is too long")

// SetMaxTopicBytes sets the bound; a value of zero or less keeps the current
// one. Call before the store takes traffic. Envelopes already stored are kept.
func (s *Store) SetMaxTopicBytes(n int) {
	if n > 0 {
		s.maxTopicBytes.Store(int64(n))
	}
}

func (s *Store) topicLimit() int {
	if v := s.maxTopicBytes.Load(); v > 0 {
		return int(v)
	}
	return DefaultMaxTopicBytes
}

// prefixCountMark is the key family of the "counted" marks: oc:<primary> holds
// one byte for each envelope whose index and origin entries the durable
// capacity counts. It is its own family, and the origin record keeps the form
// every release reads, because a rollback to a release without the marks
// restarts it on this data: it ignores the family (it scans no prefix that
// starts with "oc:") and leaves the origin records as they are, whereas it
// rewrites any record of a version it does not know as members-only for good.
// A mark left beside an envelope that release replaced only over-counts that
// envelope; one left without an envelope is dropped at the next start.
var (
	prefixCountMark = []byte("oc:")
	countMarkValue  = []byte{1}
)

func countMarkKey(primary []byte) []byte {
	return append(append([]byte{}, prefixCountMark...), primary...)
}

// countsIndexEntries decides whether the capacity counts the index and origin
// entries of env, about to be written under primary. An envelope stored before
// the count began is counted by the envelope alone (as it always was); a
// re-store of that same envelope stays so, and anything else, new or replacing
// a different envelope, is counted in full. A legacy envelope never converts:
// durable means kept.
func (s *Store) countsIndexEntries(primary []byte, old, env *Envelope) bool {
	if old == nil || envelopeOrderID(old) != envelopeOrderID(env) {
		return true
	}
	ok, err := s.db.Has(countMarkKey(primary), nil)
	return err == nil && ok
}

// putCountMark adds the mark of the envelope about to be written to batch when
// the capacity counts its index and origin entries.
func (s *Store) putCountMark(batch *leveldb.Batch, primary []byte, old, env *Envelope) {
	if s.countsIndexEntries(primary, old, env) {
		batch.Put(countMarkKey(primary), countMarkValue)
	}
}

// deleteOriginSide adds the deletes of an envelope's origin record and count
// mark to batch.
func deleteOriginSide(batch *leveldb.Batch, primary []byte) {
	batch.Delete(originSideKey(primary))
	batch.Delete(countMarkKey(primary))
}

// batchBytes sums the keys and values a batch puts.
type batchBytes struct{ size int64 }

func (b *batchBytes) Put(key, value []byte) { b.size += int64(len(key) + len(value)) }
func (b *batchBytes) Delete([]byte)         {}

// countedIndexBytes is what one counted envelope holds beside the envelope
// itself: its origin record and every index entry kept for it. The entries are
// those the write puts, so the figure follows the write.
func (s *Store) countedIndexBytes(primary, stored, record []byte) int64 {
	size := int64(len(originSideKey(primary)) + len(record))
	env, err := UnmarshalEnvelope(stored)
	if err != nil {
		return size
	}
	origin, _ := decodeOriginRecord(record, stored)
	batch := new(leveldb.Batch)
	s.addIndexPuts(batch, primary, env)
	s.addOriginIndexPuts(batch, primary, env, origin)
	var puts batchBytes
	_ = batch.Replay(&puts)
	return size + puts.size
}

// durableDiskBytes is what the durable envelopes hold on disk: the envelopes,
// plus the index and origin entries of those that carry a count mark, the ones
// stored since the capacity began counting them. Envelopes stored before that
// are counted by the envelope alone, as they were, so an upgrade leaves a
// store's counted size where it was.
func (s *Store) durableDiskBytes() int64 {
	var size int64
	iter := s.db.NewIterator(util.BytesPrefix(prefixDurable), nil)
	for iter.Next() {
		size += int64(len(iter.Key()) + len(iter.Value()))
	}
	iter.Release()
	marks := s.db.NewIterator(util.BytesPrefix(prefixCountMark), nil)
	defer marks.Release()
	for marks.Next() {
		primary := append([]byte(nil), marks.Key()[len(prefixCountMark):]...)
		stored, err := s.db.Get(primary, nil)
		if err != nil {
			continue // no envelope: the mark is dropped at the next start
		}
		record, err := s.db.Get(originSideKey(primary), nil)
		if err != nil {
			record = nil
		}
		size += int64(len(marks.Key())+len(marks.Value())) + s.countedIndexBytes(primary, stored, record)
	}
	return size
}
