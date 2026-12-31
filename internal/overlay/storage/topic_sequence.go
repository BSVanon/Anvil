package storage

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"

	"github.com/BSVanon/Anvil/internal/errclass"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// ErrMalformedTopicSequence means the durable revision cannot be captured.
var ErrMalformedTopicSequence = &errclass.FixedClass{Class: "storage_malformed_topic_sequence", Message: "storage: invalid topic sequence"}

// TopicSequence reads the topic's durable engine revision. A fresh topic starts at zero.
func (s *Storage) TopicSequence(topic string) (uint64, error) {
	body, err := s.db.Get([]byte(prefixTopicSequence+topic), nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if len(body) != 8 {
		return 0, ErrMalformedTopicSequence
	}
	return binary.BigEndian.Uint64(body), nil
}

// TopicSequenceRepairs counts repairs committed by this storage instance.
func (s *Storage) TopicSequenceRepairs() uint64 { return s.sequenceRepairs.Load() }

// TopicRevision identifies a captured revision for one topic on its storage instance.
type TopicRevision struct {
	store        *Storage
	topic        string
	seq, repairs uint64
}

// CaptureTopicRevision reads the topic sequence and committed repair count together.
func (s *Storage) CaptureTopicRevision(topic string) (TopicRevision, error) {
	s.insertMu.Lock()
	defer s.insertMu.Unlock()

	seq, err := s.TopicSequence(topic)
	if err != nil {
		return TopicRevision{}, err
	}
	return TopicRevision{store: s, topic: topic, seq: seq, repairs: s.TopicSequenceRepairs()}, nil
}

type sequenceBatch struct {
	leveldb.Batch
	repairs uint64
}

func (s *Storage) writeSequenceBatch(batch *sequenceBatch) error {
	if err := s.db.Write(&batch.Batch, nil); err != nil {
		return err
	}
	if batch.repairs != 0 {
		s.sequenceRepairs.Add(batch.repairs)
	}
	return nil
}

func (s *Storage) bumpTopicSequence(batch *sequenceBatch, topic string) error {
	seq, err := s.TopicSequence(topic)
	if err != nil && !errors.Is(err, ErrMalformedTopicSequence) {
		return err
	}
	if err == nil && seq != math.MaxUint64 {
		seq++
	} else {
		// Repair into the high half. A normal counter starts at zero.
		var draw [8]byte
		for {
			if _, err := io.ReadFull(s.topicSequenceRandom, draw[:]); err != nil {
				return fmt.Errorf("storage: generate topic sequence: %w", err)
			}
			seq = binary.BigEndian.Uint64(draw[:]) | 1<<63
			if seq != math.MaxUint64 {
				break
			}
		}
		batch.repairs++
	}
	batch.Put([]byte(prefixTopicSequence+topic), binary.BigEndian.AppendUint64(nil, seq))
	return nil
}

// bumpTxidSequences runs under insertMu. The on-disk index includes outputs
// being deleted. changedTopics also covers the primary rows staged in the batch.
func (s *Storage) bumpTxidSequences(batch *sequenceBatch, txid *chainhash.Hash, changedTopics ...string) error {
	topics := make(map[string]struct{}, len(changedTopics))
	for _, topic := range changedTopics {
		topics[topic] = struct{}{}
	}
	prefix := txidIndexPrefix(txid)
	iter := s.db.NewIterator(util.BytesPrefix(prefix), nil)
	defer iter.Release()
	for iter.Next() {
		if topic, _, ok := parseTxidIndexKey(iter.Key(), string(prefix)); ok {
			topics[topic] = struct{}{}
		}
	}
	if err := iter.Error(); err != nil {
		return err
	}
	for topic := range topics {
		if err := s.bumpTopicSequence(batch, topic); err != nil {
			return err
		}
	}
	return nil
}

// CommitIfRevision writes a topic's annotation batch if its sequence and the
// storage instance's committed repair count still match the capture.
func (s *Storage) CommitIfRevision(topic string, rev TopicRevision, batch *leveldb.Batch) (bool, error) {
	if batch == nil {
		return false, errors.New("storage: nil annotation batch")
	}
	s.insertMu.Lock()
	defer s.insertMu.Unlock()

	keys := annotationBatchKeys{
		batchPrefix: batchAnnotators.lookup(topic).prefix,
		spendPrefix: spendAnnotators.lookup(topic).prefix,
	}
	if err := batch.Replay(&keys); err != nil {
		return false, err
	}
	if keys.invalid {
		return false, errAnnotationKey
	}
	if rev.store != s || rev.topic != topic || s.TopicSequenceRepairs() != rev.repairs {
		return false, nil
	}
	current, err := s.TopicSequence(topic)
	if errors.Is(err, ErrMalformedTopicSequence) {
		return false, nil
	}
	if err != nil || current != rev.seq {
		return false, err
	}
	if batch.Len() == 0 {
		return true, nil
	}
	if err := s.db.Write(batch, nil); err != nil {
		return false, err
	}
	return true, nil
}

type annotationBatchKeys struct {
	batchPrefix, spendPrefix string
	invalid                  bool
}

func (k *annotationBatchKeys) Put(key, _ []byte) { k.Delete(key) }
func (k *annotationBatchKeys) Delete(key []byte) {
	allowed := (k.batchPrefix != "" && strings.HasPrefix(string(key), k.batchPrefix)) ||
		(k.spendPrefix != "" && strings.HasPrefix(string(key), k.spendPrefix))
	k.invalid = k.invalid || !allowed
}
