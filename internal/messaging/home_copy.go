package messaging

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/BSVanon/Anvil/internal/counters"
	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// HomeMessageCopy is the message-box member of the generic home-copy family.
// AttestedBy preserves the inbox slot across homes; EgressFloor preserves the
// provenance restriction without adding storage metadata to Message itself.
type HomeMessageCopy struct {
	Message
	AttestedBy  string               `json:"senderAttestedBy"`
	EgressFloor envelope.EgressFloor `json:"egressFloor"`
	// Toll is the owner's toll receipt (toll.go). This named-home copy is the
	// only wire form that carries it, and only to the owner's own homes: it
	// keeps the receipt readable where an acknowledgement is made.
	Toll *TollReceipt `json:"toll,omitempty"`
}

// ForEachHomeMessagePage streams one owner's stored messages across all boxes.
func (s *Store) ForEachHomeMessagePage(recipient string, size int, fn func([]HomeMessageCopy) error) error {
	recipient, err := normalizeRecipient(recipient)
	if err != nil {
		return err
	}
	if size < 1 {
		size = 1
	}
	prefix := append(append([]byte(nil), prefixPrimary...), recipient...)
	iter := s.db.NewIterator(util.BytesPrefix(prefix), nil)
	defer iter.Release()
	page := make([]HomeMessageCopy, 0, size)
	for iter.Next() {
		record, decodeErr := decodeRecord(iter.Value())
		if decodeErr != nil || record.Recipient != recipient {
			continue
		}
		page = append(page, HomeMessageCopy{
			Message: record.Message, AttestedBy: record.AttestedBy, EgressFloor: record.EgressFloor,
			Toll: record.Toll,
		})
		if len(page) == size {
			if err := fn(append([]HomeMessageCopy(nil), page...)); err != nil {
				return err
			}
			page = page[:0]
		}
	}
	if err := iter.Error(); err != nil {
		return err
	}
	if len(page) > 0 {
		return fn(page)
	}
	return nil
}

// DeliverHomeMessageCopy stores a copy with normal inbox/pair/node quotas and
// message-ID idempotence. The caller authenticates the source home and merges
// the ingress provenance floor before calling.
func (s *Store) DeliverHomeMessageCopy(copy HomeMessageCopy) (bool, error) {
	if err := ValidateForwardMessage(&copy.Message); err != nil {
		return false, err
	}
	return s.deliverValidatedHomeMessageCopy(copy)
}

// DeliverHomeQueueCopy admits the queue:<id> sender form used only by the
// authenticated named-home queue_data family.
func (s *Store) DeliverHomeQueueCopy(copy HomeMessageCopy) (bool, error) {
	const queuePrefix = "queue:"
	queueID := strings.TrimPrefix(copy.Sender, queuePrefix)
	decoded, err := hex.DecodeString(queueID)
	if !strings.HasPrefix(copy.Sender, queuePrefix) || len(decoded) != 16 || err != nil ||
		queueID != strings.ToLower(queueID) || ValidateClientMessageID(copy.MessageID) != nil {
		return false, ErrInvalidSender
	}
	if err := validateMessage(&copy.Message, false); err != nil {
		return false, err
	}
	return s.deliverValidatedHomeMessageCopy(copy)
}

func (s *Store) deliverValidatedHomeMessageCopy(copy HomeMessageCopy) (bool, error) {
	copy.Sender = strings.ToLower(copy.Sender)
	copy.Recipient = strings.ToLower(copy.Recipient)
	if copy.AttestedBy == "" {
		return false, ErrInvalidOriginNode
	}
	record := &StoredMessage{
		Message: copy.Message, AttestedBy: strings.ToLower(copy.AttestedBy),
		ReceivedAt: s.now().Unix(), EgressFloor: copy.EgressFloor, Toll: copy.Toll.checked(),
	}
	inserted, existing, err := s.insertAndNotifyByMessageID(record, true)
	if err != nil {
		return false, err
	}
	if !inserted && existing != nil {
		return false, nil
	}
	return inserted, nil
}

func (s *Store) insertAndNotifyByMessageID(record *StoredMessage, checkAck bool) (bool, *StoredMessage, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if checkAck {
		if acknowledged, err := s.acknowledgedCopyLocked(record); err != nil || acknowledged {
			return false, nil, err
		}
	}
	primaries, err := s.primariesForIDLocked(record.Recipient, record.MessageID)
	if err != nil {
		return false, nil, err
	}
	for _, primary := range primaries {
		raw, readErr := s.db.Get(primary, nil)
		if errors.Is(readErr, leveldb.ErrNotFound) {
			continue
		}
		if readErr != nil {
			return false, nil, readErr
		}
		existing, decodeErr := decodeRecord(raw)
		if decodeErr != nil {
			return false, nil, decodeErr
		}
		if existing.Sender == record.Sender && existing.MessageBox == record.MessageBox && existing.Body == record.Body {
			return false, existing, nil
		}
		return false, nil, ErrDuplicateMessage
	}
	if err := s.insertLocked(record, true); err != nil {
		return false, nil, fmt.Errorf("store home message copy: %w", err)
	}
	s.enqueueNotificationLocked(record)
	counters.Delivered.Inc()
	return true, nil, nil
}
