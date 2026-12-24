package messaging

import (
	"bytes"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// The inbox slot. A message occupies (recipient, origin node, sender, ID):
// the origin node is the node that authenticated the sender ("local" for a
// send made at this node, the forward's OriginNode for a forward). Two
// messages that differ in any of these coexist in one inbox, and a forward
// from one origin can never occupy, replace or suppress another origin's
// message, whatever it claims as the sender or the ID binding.

func sameSlot(a, b *StoredMessage) bool {
	return a.Recipient == b.Recipient && a.MessageID == b.MessageID &&
		strings.EqualFold(a.AttestedBy, b.AttestedBy) && strings.EqualFold(a.Sender, b.Sender)
}

// slotRecordLocked reports whether record's slot is taken. When the occupant
// can be read it is returned; an occupant that cannot be read still counts as
// taking the slot. Records stored before slots existed carry only the
// (recipient, ID) pointer, so that pointer is read too and compared by the
// record's own origin and sender. The caller holds writeMu.
func (s *Store) slotRecordLocked(record *StoredMessage) (*StoredMessage, bool, error) {
	_, occupant, taken, err := s.slotOccupantLocked(record)
	return occupant, taken, err
}

// slotOccupantLocked is slotRecordLocked that also returns the occupant's
// primary key. The caller holds writeMu.
func (s *Store) slotOccupantLocked(record *StoredMessage) ([]byte, *StoredMessage, bool, error) {
	if primary, err := s.db.Get(recordSlotKey(record), nil); err == nil {
		occupant, taken, err := s.readOccupantLocked(primary)
		return primary, occupant, taken, err
	} else if !errors.Is(err, leveldb.ErrNotFound) {
		return nil, nil, false, fmt.Errorf("read message slot: %w", err)
	}
	primary, err := s.db.Get(indexKey(record.Recipient, record.MessageID), nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return nil, nil, false, nil
	}
	if err != nil {
		return nil, nil, false, fmt.Errorf("read message index: %w", err)
	}
	occupant, taken, err := s.readOccupantLocked(primary)
	if err != nil || occupant == nil {
		return primary, occupant, taken, err
	}
	if !sameSlot(occupant, record) {
		return nil, nil, false, nil
	}
	return primary, occupant, true, nil
}

func (s *Store) readOccupantLocked(primary []byte) (*StoredMessage, bool, error) {
	data, err := s.db.Get(primary, nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read stored message: %w", err)
	}
	occupant, err := decodeRecord(data)
	if err != nil {
		return nil, true, nil
	}
	return occupant, true, nil
}

// primariesForIDLocked lists the primary keys of every message in the inbox
// that carries messageID, whatever its origin or sender.
func (s *Store) primariesForIDLocked(recipient, messageID string) ([][]byte, error) {
	var out [][]byte
	add := func(primary []byte) {
		for _, have := range out {
			if bytes.Equal(have, primary) {
				return
			}
		}
		out = append(out, append([]byte(nil), primary...))
	}
	iter := s.db.NewIterator(util.BytesPrefix(slotPrefix(recipient, messageID)), nil)
	for iter.Next() {
		add(iter.Value())
	}
	iter.Release()
	if err := iter.Error(); err != nil {
		return nil, fmt.Errorf("iterate message slots: %w", err)
	}
	primary, err := s.db.Get(indexKey(recipient, messageID), nil)
	if err == nil {
		add(primary)
	} else if !errors.Is(err, leveldb.ErrNotFound) {
		return nil, fmt.Errorf("read message index: %w", err)
	}
	return out, nil
}

// copyTombstoneID names the acknowledgement of one stored copy: the ID, the
// slot and the message's signed Timestamp, separated by NUL (which no valid
// message ID holds). A late or replayed copy of that message matches; a fresh
// send, which carries a new Timestamp, does not.
func copyTombstoneID(r *StoredMessage, localIdentity string) string {
	origin := strings.ToLower(r.AttestedBy)
	if origin == "local" && localIdentity != "" {
		origin = strings.ToLower(localIdentity)
	}
	return r.MessageID + "\x00" + origin + "\x00" +
		strings.ToLower(r.Sender) + "\x00" + strconv.FormatInt(r.Timestamp, 10)
}

// acknowledgedCopyLocked reports whether record is a late copy of a message
// its recipient already acknowledged. An acknowledgement of an ID the inbox
// did not hold (recorded under the bare ID) matches any copy of that ID signed
// no later than the acknowledgement.
func (s *Store) acknowledgedCopyLocked(record *StoredMessage) (bool, error) {
	if _, ok, err := s.ackTimeLocked(record.Recipient, copyTombstoneID(record, "")); err != nil || ok {
		return ok, err
	}
	at, ok, err := s.ackTimeLocked(record.Recipient, record.MessageID)
	if err != nil || !ok {
		return false, err
	}
	return record.Timestamp <= at, nil
}

// BatchCopy is one recipient's copy of a batch send. Store false is a
// forward-only copy (nothing is kept at this node); TTLSeconds above zero
// keeps the copy for that long instead of ttl_seconds. Relay marks a copy
// kept at a node that is not the recipient's home: the recipient may have
// acknowledged the held copy elsewhere, so a newer send of the same slot with
// another body replaces it instead of being refused as a duplicate.
type BatchCopy struct {
	Message    Message
	Store      bool
	TTLSeconds int64
	Relay      bool
}

// CommitBatch stores every copy of a batch or none. The quota and slot checks
// run under the write lock, over the whole batch, and the stored copies reach
// disk in one write. A copy whose slot already holds the same message (same
// box and body, still unacknowledged) counts as delivered and is not stored
// twice; the same slot with a different message is ErrDuplicateMessage,
// unless the copy is a Relay copy signed after the held one, which replaces
// it (see supersede.go).
// stored[i] reports whether copy i was newly written. Each copy's Message
// comes back normalized, with the Timestamp the stored record carries, ready
// to forward.
func (s *Store) CommitBatch(copies []BatchCopy, originNode string) ([]bool, error) {
	records := make([]*StoredMessage, len(copies))
	for i := range copies {
		msg := copies[i].Message
		_, record, err := s.prepareSend(&msg, originNode)
		if err != nil {
			return nil, err
		}
		if copies[i].TTLSeconds > 0 {
			record.ExpiryBase = expiryBaseFor(record.ReceivedAt, copies[i].TTLSeconds, s.opts.TTLSeconds)
		}
		records[i] = record
		copies[i].Message = record.Message
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx := s.beginInsert()
	stored := make([]bool, len(copies))
	taken := make(map[string]struct{}, len(copies))
	for i, record := range records {
		if !copies[i].Store {
			continue
		}
		primary, occupant, occupied, err := s.slotOccupantLocked(record)
		if err != nil {
			return nil, err
		}
		if _, dup := taken[string(recordSlotKey(record))]; dup {
			return nil, ErrDuplicateMessage
		}
		if occupied {
			same := occupant != nil && occupant.Body == record.Body && occupant.MessageBox == record.MessageBox
			if same {
				copies[i].Message = occupant.Message
				continue
			}
			if !copies[i].Relay || !supersedes(record, occupant) {
				return nil, ErrDuplicateMessage
			}
			if err := tx.remove(primary, occupant); err != nil {
				return nil, err
			}
		}
		if err := tx.add(record, true); err != nil {
			return nil, err
		}
		taken[string(recordSlotKey(record))] = struct{}{}
		stored[i] = true
	}
	if err := tx.commit(nil); err != nil {
		return nil, err
	}
	for i, record := range records {
		if stored[i] {
			s.enqueueNotificationLocked(record)
			countDelivered(record)
		}
	}
	return stored, nil
}

// Acknowledge deletes every message in the recipient's inbox that carries one
// of ids, whatever its origin or sender, and records a tombstone per deleted
// message so a late copy of it is dropped. An ID the inbox does not hold gets
// a bare-ID tombstone.
func (s *Store) Acknowledge(recipient string, ids []string) (int, error) {
	n, _, err := s.AcknowledgeEntries(recipient, ids, "")
	return n, err
}

// AcknowledgeEntries is Acknowledge that also returns the tombstone entries it
// wrote, one per deleted copy (ID, origin, sender and signed Timestamp) and the
// bare ID for an ID the inbox did not hold. A home sends these to the
// recipient's other homes so each deletes only the copies that were
// acknowledged.
func (s *Store) AcknowledgeEntries(recipient string, ids []string, localIdentity string) (int, []string, error) {
	recipient, err := normalizeRecipient(recipient)
	if err != nil {
		return 0, nil, err
	}
	for _, id := range ids {
		if err := ValidateClientMessageID(id); err != nil {
			return 0, nil, err
		}
	}
	var entries []string
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	deleted := 0
	for _, id := range ids {
		primaries, err := s.primariesForIDLocked(recipient, id)
		if err != nil {
			return deleted, entries, err
		}
		tombstones := make([]string, 0, len(primaries))
		sent := make([]string, 0, len(primaries))
		for _, primary := range primaries {
			data, err := s.db.Get(primary, nil)
			if errors.Is(err, leveldb.ErrNotFound) {
				continue
			}
			if err != nil {
				return deleted, entries, fmt.Errorf("read stored message: %w", err)
			}
			record, err := decodeRecord(data)
			if err != nil {
				return deleted, entries, fmt.Errorf("decode stored message: %w", err)
			}
			if ok, err := s.deletePrimaryLocked(primary); err != nil {
				return deleted, entries, err
			} else if ok {
				deleted++
				tombstones = append(tombstones, copyTombstoneID(record, ""))
				sent = append(sent, copyTombstoneID(record, localIdentity))
			}
		}
		if len(tombstones) == 0 {
			tombstones = append(tombstones, id)
			sent = []string{id + "\x00" + strconv.FormatInt(s.now().Unix(), 10)}
		}
		entries = append(entries, sent...)
		if err := s.putAckTombstonesLocked(recipient, tombstones); err != nil {
			return deleted, entries, fmt.Errorf("store acknowledgement tombstone: %w", err)
		}
	}
	return deleted, entries, nil
}
