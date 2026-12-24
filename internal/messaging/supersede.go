package messaging

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/syndtr/goleveldb/leveldb"

	"github.com/BSVanon/Anvil/internal/counters"
)

// A copy held at a node that is not the recipient's home may already be
// acknowledged at the home: acknowledgements travel only between homes. A
// newer send of the same slot (recipient, origin, sender, ID) therefore
// replaces such a copy instead of being refused or dropped, so a resend
// reaches the home. Only the slot's own origin signs a copy of the slot, and
// only a strictly later signed Timestamp replaces, so a replay or an echo of
// the held send changes nothing.

// supersedes reports whether record is a later send of occupant's slot.
func supersedes(record, occupant *StoredMessage) bool {
	return occupant != nil && sameSlot(occupant, record) && record.Timestamp > occupant.Timestamp
}

// remove deletes the stored message at primary in the same transaction, with
// its counters, so a replacement is judged and written as one change.
func (tx *insertTxn) remove(primary []byte, record *StoredMessage) error {
	bodyBytes := int64(len(record.Body))
	for _, key := range [][]byte{pairCounterKey(record.Sender, record.Recipient), inboxCounterKey(record.Recipient), keyNodeCounter} {
		c, err := tx.counter(key)
		if err != nil {
			return err
		}
		c.value.Count--
		c.value.Bytes -= bodyBytes
	}
	tx.batch.Delete(primary)
	tx.batch.Delete(recordSlotKey(record))
	tx.batch.Delete(expiryKey(effectiveExpiryBase(record), primary))
	pointer := indexKey(record.Recipient, record.MessageID)
	current, err := tx.s.db.Get(pointer, nil)
	if err != nil && !errors.Is(err, leveldb.ErrNotFound) {
		return fmt.Errorf("read message index: %w", err)
	}
	if err == nil && bytes.Equal(current, primary) {
		tx.batch.Delete(pointer)
		if tx.unpointed == nil {
			tx.unpointed = make(map[string]struct{})
		}
		tx.unpointed[string(pointer)] = struct{}{}
	}
	return nil
}

// insertSupersedingAndNotify is insertAndNotify for a relay copy: a held copy
// of the same slot signed earlier is replaced by record.
func (s *Store) insertSupersedingAndNotify(record *StoredMessage) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if acknowledged, err := s.acknowledgedCopyLocked(record); err != nil || acknowledged {
		return false, err
	}
	primary, occupant, occupied, err := s.slotOccupantLocked(record)
	if err != nil {
		return false, err
	}
	tx := s.beginInsert()
	if occupied {
		if !supersedes(record, occupant) {
			return false, nil
		}
		if err := tx.remove(primary, occupant); err != nil {
			return false, err
		}
	}
	if err := tx.add(record, true); err != nil {
		return false, err
	}
	if err := tx.commit(nil); err != nil {
		return false, err
	}
	s.enqueueNotificationLocked(record)
	counters.Delivered.Inc()
	return true, nil
}
