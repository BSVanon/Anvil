package messaging

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/syndtr/goleveldb/leveldb"
)

const (
	defaultTTLSeconds       = int64(7 * 24 * 60 * 60)
	defaultMaxPairMessages  = int64(1000)
	defaultMaxPairBytes     = int64(64 << 20)
	defaultMaxStoreMessages = int64(1000000)
	defaultMaxStoreBytes    = int64(2 << 30)
)

type counter struct {
	Count int64 `json:"count"`
	Bytes int64 `json:"bytes"`
}

func normalizeOptions(opts Options) Options {
	if opts.TTLSeconds <= 0 {
		opts.TTLSeconds = defaultTTLSeconds
	}
	if opts.MaxPairMessages <= 0 {
		opts.MaxPairMessages = defaultMaxPairMessages
	}
	if opts.MaxPairBytes <= 0 {
		opts.MaxPairBytes = defaultMaxPairBytes
	}
	if opts.MaxStoreMessages <= 0 {
		opts.MaxStoreMessages = defaultMaxStoreMessages
	}
	if opts.MaxStoreBytes <= 0 {
		opts.MaxStoreBytes = defaultMaxStoreBytes
	}
	if opts.MaxInboxMessages < 0 {
		opts.MaxInboxMessages = 0
	}
	if opts.MaxInboxBytes < 0 {
		opts.MaxInboxBytes = 0
	}
	return opts
}

func readCounter(db *leveldb.DB, key []byte) (counter, error) {
	var value counter
	raw, err := db.Get(key, nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return value, nil
	}
	if err != nil {
		return value, err
	}
	if err := json.Unmarshal(raw, &value); err != nil {
		return value, fmt.Errorf("decode quota counter: %w", err)
	}
	return value, nil
}

func putCounter(batch *leveldb.Batch, key []byte, value counter) error {
	if value.Count < 0 {
		value.Count = 0
	}
	if value.Bytes < 0 {
		value.Bytes = 0
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	batch.Put(key, raw)
	return nil
}

func exceeds(current counter, bodyBytes, maxMessages, maxBytes int64) bool {
	return (maxMessages > 0 && current.Count+1 > maxMessages) ||
		(maxBytes > 0 && current.Bytes+bodyBytes > maxBytes)
}

func (s *Store) insert(record *StoredMessage, enforce bool) error {
	inserted, err := s.insertIfAbsent(record, enforce)
	if err != nil {
		return err
	}
	if !inserted {
		return ErrDuplicateMessage
	}
	return nil
}

func (s *Store) insertIfAbsent(record *StoredMessage, enforce bool) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if _, occupied, err := s.slotRecordLocked(record); err != nil || occupied {
		return false, err
	}
	return true, s.insertLocked(record, enforce)
}

func (s *Store) insertLocked(record *StoredMessage, enforce bool) error {
	return s.insertLockedWithDeletes(record, enforce, nil)
}

func (s *Store) insertLockedWithDeletes(record *StoredMessage, enforce bool, deleteKeys [][]byte) error {
	tx := s.beginInsert()
	if err := tx.add(record, enforce); err != nil {
		return err
	}
	return tx.commit(deleteKeys)
}

// insertTxn collects any number of inserts into one leveldb batch, with the
// quota counters carried across the copies so a batch is judged as a whole.
// The caller holds writeMu from beginInsert until commit.
type insertTxn struct {
	s        *Store
	batch    *leveldb.Batch
	seq      uint64
	counters map[string]*txnCounter
	order    []string
	pointed  map[string]struct{}
	// unpointed holds (recipient, id) pointers this transaction deletes (see
	// remove), so an add in the same transaction may point them again.
	unpointed map[string]struct{}
}

type txnCounter struct {
	key   []byte
	value counter
}

func (s *Store) beginInsert() *insertTxn {
	return &insertTxn{
		s: s, batch: new(leveldb.Batch), seq: s.seq,
		counters: make(map[string]*txnCounter), pointed: make(map[string]struct{}),
	}
}

func (tx *insertTxn) counter(key []byte) (*txnCounter, error) {
	if c, ok := tx.counters[string(key)]; ok {
		return c, nil
	}
	value, err := readCounter(tx.s.db, key)
	if err != nil {
		return nil, err
	}
	c := &txnCounter{key: key, value: value}
	tx.counters[string(key)] = c
	tx.order = append(tx.order, string(key))
	return c, nil
}

func (tx *insertTxn) add(record *StoredMessage, enforce bool) error {
	s := tx.s
	if record.ReceivedAt <= 0 {
		record.ReceivedAt = s.now().Unix()
	}
	bodyBytes := int64(len(record.Body))
	pair, err := tx.counter(pairCounterKey(record.Sender, record.Recipient))
	if err != nil {
		return err
	}
	inbox, err := tx.counter(inboxCounterKey(record.Recipient))
	if err != nil {
		return err
	}
	node, err := tx.counter(keyNodeCounter)
	if err != nil {
		return err
	}
	if enforce {
		if exceeds(pair.value, bodyBytes, s.opts.MaxPairMessages, s.opts.MaxPairBytes) {
			return ErrPairQuota
		}
		if exceeds(inbox.value, bodyBytes, s.opts.MaxInboxMessages, s.opts.MaxInboxBytes) {
			return ErrInboxQuota
		}
		if exceeds(node.value, bodyBytes, s.opts.MaxStoreMessages, s.opts.MaxStoreBytes) {
			return ErrStoreFull
		}
	}
	data, err := encodeRecord(record)
	if err != nil {
		return fmt.Errorf("marshal message: %w", err)
	}
	tx.seq++
	primary := primaryKey(record.Recipient, record.MessageBox, tx.seq)
	tx.batch.Put(primary, data)
	tx.batch.Put(recordSlotKey(record), primary)
	// The (recipient, id) pointer names the first message to take an ID. It
	// serves older readers and acknowledgement by ID; the slot key decides
	// uniqueness.
	pointer := indexKey(record.Recipient, record.MessageID)
	if _, done := tx.pointed[string(pointer)]; !done {
		_, removed := tx.unpointed[string(pointer)]
		if held, err := s.db.Has(pointer, nil); err != nil {
			return fmt.Errorf("read message index: %w", err)
		} else if !held || removed {
			tx.batch.Put(pointer, primary)
		}
		tx.pointed[string(pointer)] = struct{}{}
	}
	tx.batch.Put(expiryKey(effectiveExpiryBase(record), primary), nil)
	for _, c := range []*txnCounter{pair, inbox, node} {
		c.value.Count++
		c.value.Bytes += bodyBytes
	}
	return nil
}

func (tx *insertTxn) commit(deleteKeys [][]byte) error {
	putUint64(tx.batch, keyMetaSeq, tx.seq)
	for _, key := range deleteKeys {
		tx.batch.Delete(key)
	}
	for _, name := range tx.order {
		c := tx.counters[name]
		if err := putCounter(tx.batch, c.key, c.value); err != nil {
			return err
		}
	}
	if err := tx.s.db.Write(tx.batch, nil); err != nil {
		return fmt.Errorf("store message: %w", err)
	}
	tx.s.seq = tx.seq
	return nil
}

func (s *Store) deletePrimaryLocked(primary []byte) (bool, error) {
	data, err := s.db.Get(primary, nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	record, err := decodeRecord(data)
	if err != nil {
		return false, fmt.Errorf("decode stored message: %w", err)
	}
	pairKey := pairCounterKey(record.Sender, record.Recipient)
	inboxKey := inboxCounterKey(record.Recipient)
	pair, err := readCounter(s.db, pairKey)
	if err != nil {
		return false, err
	}
	inbox, err := readCounter(s.db, inboxKey)
	if err != nil {
		return false, err
	}
	node, err := readCounter(s.db, keyNodeCounter)
	if err != nil {
		return false, err
	}
	bodyBytes := int64(len(record.Body))
	pair.Count--
	pair.Bytes -= bodyBytes
	inbox.Count--
	inbox.Bytes -= bodyBytes
	node.Count--
	node.Bytes -= bodyBytes
	batch := new(leveldb.Batch)
	batch.Delete(primary)
	batch.Delete(recordSlotKey(record))
	pointer := indexKey(record.Recipient, record.MessageID)
	if current, err := s.db.Get(pointer, nil); err == nil && bytes.Equal(current, primary) {
		batch.Delete(pointer)
	}
	batch.Delete(expiryKey(effectiveExpiryBase(record), primary))
	if pair.Count <= 0 {
		batch.Delete(pairKey)
	} else if err := putCounter(batch, pairKey, pair); err != nil {
		return false, err
	}
	if inbox.Count <= 0 {
		batch.Delete(inboxKey)
	} else if err := putCounter(batch, inboxKey, inbox); err != nil {
		return false, err
	}
	// Keep qn: at zero while deleting empty pair/inbox counters so Count can identify an initialized store.
	if err := putCounter(batch, keyNodeCounter, node); err != nil {
		return false, err
	}
	if err := s.db.Write(batch, nil); err != nil {
		return false, fmt.Errorf("delete message: %w", err)
	}
	return true, nil
}
