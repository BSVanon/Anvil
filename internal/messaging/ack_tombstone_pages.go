package messaging

import (
	"strconv"
	"strings"

	"github.com/syndtr/goleveldb/leveldb/util"
)

// ForEachAcknowledgementPage streams persistent acknowledgement entries for one
// recipient, each once. A per-copy entry carries the ID, origin, sender and
// signed Timestamp, so a home applying it deletes only that copy. It is used
// by private-home reconnect anti-entropy.
func (s *Store) ForEachAcknowledgementPage(
	recipient string,
	size int,
	localIdentity string,
	fn func([]string) error,
) error {
	recipient, err := normalizeRecipient(recipient)
	if err != nil {
		return err
	}
	if size < 1 {
		size = 1
	}
	s.expireAckTombstones()
	prefix := ackRecipientPrefix(recipient)
	iter := s.db.NewIterator(util.BytesPrefix(prefix), nil)
	defer iter.Release()
	page := make([]string, 0, size)
	messageOffset := len(prefix) + 8
	cutoff := s.ackCutoff()
	for iter.Next() {
		if len(iter.Key()) <= messageOffset || ackTimestampFromIndex(iter.Key(), len(prefix)) < cutoff {
			continue
		}
		entry := string(iter.Key()[messageOffset:])
		// A tombstone of an ID acknowledged while not held names no message, so
		// it goes out with its acknowledgement time: a home deletes only copies
		// signed at or before it, never a later fresh send of the ID.
		if !strings.Contains(entry, "\x00") {
			entry += "\x00" + strconv.FormatInt(ackTimestampFromIndex(iter.Key(), len(prefix)), 10)
		}
		entry = translateAckEntryOrigin(entry, "local", localIdentity)
		// A tombstone written before acknowledgement IDs were checked can
		// hold any string; a home drops a whole page that carries one entry
		// it refuses, so such a tombstone is never sent.
		if !ValidAckEntry(entry) {
			continue
		}
		page = append(page, entry)
		if len(page) == size {
			if err := fn(append([]string(nil), page...)); err != nil {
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
