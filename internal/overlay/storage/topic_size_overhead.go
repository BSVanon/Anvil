package storage

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/syndtr/goleveldb/leveldb"
)

// topicOverheadKey holds the allowance bytes a topic's counter carries
// (TopicSize.Overhead). The counter itself (topicSizeKey) stays the 16-byte
// record every release reads: a release that does not know the allowance
// refuses a longer counter, and then fails the delete of any output of a topic
// it does not rebuild at start. This key is one such a release never reads; it
// rebuilds the counter without it, and the next start of this release rebuilds
// both from the records.
func topicOverheadKey(topic string) []byte { return []byte(prefixTopicOverhead + topic) }

// putTopicSize adds the counter and its allowance to batch. A topic with no
// allowance keeps no allowance key.
func putTopicSize(batch *leveldb.Batch, topic string, size TopicSize) {
	batch.Put(topicSizeKey(topic), encodeTopicSize(size))
	if size.Overhead == 0 {
		batch.Delete(topicOverheadKey(topic))
		return
	}
	encoded := make([]byte, 8)
	binary.BigEndian.PutUint64(encoded, size.Overhead)
	batch.Put(topicOverheadKey(topic), encoded)
}

// TopicStoredSize returns the counter kept for topic. ok is false until the
// counter has been built by RebuildTopicSize; writes before that do not keep it.
// The two keys are read one after the other, so a reader outside insertMu can
// see one write's change to one of them and not the other; it is then off by
// that write alone, as an admission check already is by the writes in flight.
// The writers read under insertMu and cannot see it.
func (s *Storage) TopicStoredSize(topic string) (size TopicSize, ok bool, err error) {
	encoded, err := s.db.Get(topicSizeKey(topic), nil)
	if err != nil {
		if errors.Is(err, leveldb.ErrNotFound) {
			return TopicSize{}, false, nil
		}
		return TopicSize{}, false, fmt.Errorf("storage: read topic size: %w", err)
	}
	size, err = decodeTopicSize(encoded)
	if err != nil {
		return TopicSize{}, false, err
	}
	overhead, err := s.db.Get(topicOverheadKey(topic), nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return size, true, nil
	}
	if err != nil {
		return TopicSize{}, false, fmt.Errorf("storage: read topic size: %w", err)
	}
	if len(overhead) != 8 {
		return TopicSize{}, false, errors.New("storage: invalid topic size record")
	}
	size.Overhead = binary.BigEndian.Uint64(overhead)
	return size, true, nil
}
