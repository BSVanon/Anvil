package messaging

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/syndtr/goleveldb/leveldb"
)

// An acknowledgement entry travels between a recipient's private homes as one
// string. A per-copy entry is "id NUL origin NUL sender NUL timestamp": the
// slot of one acknowledged message and its signed Timestamp. An up-to entry is
// "id NUL time": an ID acknowledged while no copy was held, at that time; it
// covers copies signed at or before it. A bare entry (no NUL) is an ID alone,
// as older homes send it.

const maxAckEntryPartBytes = 140

// ackEntry is a parsed per-copy acknowledgement entry.
type ackEntry struct {
	id, origin, sender string
	timestamp          int64
	upTo               bool
}

func parseAckEntry(entry string) (ackEntry, bool) {
	parts := strings.Split(entry, "\x00")
	if len(parts) == 2 {
		ts, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil || ValidateClientMessageID(parts[0]) != nil {
			return ackEntry{}, false
		}
		return ackEntry{id: parts[0], timestamp: ts, upTo: true}, true
	}
	if len(parts) != 4 {
		return ackEntry{}, false
	}
	ts, err := strconv.ParseInt(parts[3], 10, 64)
	if err != nil || ValidateClientMessageID(parts[0]) != nil ||
		parts[1] == "" || len(parts[1]) > maxAckEntryPartBytes ||
		parts[2] == "" || len(parts[2]) > maxAckEntryPartBytes {
		return ackEntry{}, false
	}
	return ackEntry{id: parts[0], origin: parts[1], sender: parts[2], timestamp: ts}, true
}

func formatAckEntry(entry ackEntry) string {
	if entry.upTo {
		return entry.id + "\x00" + strconv.FormatInt(entry.timestamp, 10)
	}
	return entry.id + "\x00" + entry.origin + "\x00" + entry.sender + "\x00" +
		strconv.FormatInt(entry.timestamp, 10)
}

func translateAckEntryOrigin(entry, from, to string) string {
	parsed, ok := parseAckEntry(entry)
	if !ok || parsed.upTo || from == "" || to == "" || !strings.EqualFold(parsed.origin, from) {
		return entry
	}
	parsed.origin = strings.ToLower(to)
	return formatAckEntry(parsed)
}

// ValidAckEntry reports whether entry is a well-formed bare or per-copy
// acknowledgement entry.
func ValidAckEntry(entry string) bool {
	if !strings.Contains(entry, "\x00") {
		return ValidateClientMessageID(entry) == nil
	}
	_, ok := parseAckEntry(entry)
	return ok
}

// ApplyAcknowledgementEntries applies entries received from another of the
// recipient's homes. A per-copy entry becomes a slot tombstone and deletes the
// held copy of that slot only when it was signed at or before the entry's
// Timestamp, so a fresh send of the same ID is never touched. An up-to entry
// does the same for every copy of the ID signed at or before its time, and
// blocks later copies signed no later than that. A bare entry, which only a
// home older than
// copy-aware acknowledgements sends, deletes the copies of that ID held now
// and leaves no tombstone: it cannot name the acknowledged message, so it
// must not block or delete anything that arrives after it. Such a home
// replays its bare entries on every reconnect, so a bare entry deletes
// nothing once this home holds an acknowledgement tombstone of the ID: the
// acknowledgement was applied here already, and what is held now arrived
// after it. It returns the number of messages deleted.
func (s *Store) ApplyAcknowledgementEntries(recipient string, entries []string, localIdentity string) (int, error) {
	recipient, err := normalizeRecipient(recipient)
	if err != nil {
		return 0, err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	deleted := 0
	for _, entry := range entries {
		if !ValidAckEntry(entry) {
			continue
		}
		parsed, structured := parseAckEntry(entry)
		perCopy := structured && !parsed.upTo
		if now := s.now().Unix(); structured && parsed.upTo && parsed.timestamp > now {
			parsed.timestamp = now
		}
		if perCopy && strings.EqualFold(parsed.origin, localIdentity) {
			parsed.origin = "local"
			entry = formatAckEntry(parsed)
		}
		id := entry
		if structured {
			id = parsed.id
		} else if applied, err := s.acknowledgedIDLocked(recipient, id); err != nil {
			return deleted, err
		} else if applied {
			continue
		}
		primaries, err := s.primariesForIDLocked(recipient, id)
		if err != nil {
			return deleted, err
		}
		var tombstones []string
		for _, primary := range primaries {
			data, err := s.db.Get(primary, nil)
			if errors.Is(err, leveldb.ErrNotFound) {
				continue
			}
			if err != nil {
				return deleted, fmt.Errorf("read stored message: %w", err)
			}
			record, err := decodeRecord(data)
			if err != nil {
				return deleted, fmt.Errorf("decode stored message: %w", err)
			}
			if structured && record.Timestamp > parsed.timestamp {
				continue
			}
			if perCopy && (!strings.EqualFold(record.AttestedBy, parsed.origin) ||
				!strings.EqualFold(record.Sender, parsed.sender)) {
				continue
			}
			if ok, err := s.deletePrimaryLocked(primary); err != nil {
				return deleted, err
			} else if ok {
				deleted++
				if !perCopy {
					tombstones = append(tombstones, copyTombstoneID(record, ""))
				}
			}
		}
		if perCopy {
			tombstones = append(tombstones, entry)
		}
		if err := s.putAckTombstonesLocked(recipient, tombstones); err != nil {
			return deleted, fmt.Errorf("store acknowledgement tombstone: %w", err)
		}
		if structured && parsed.upTo {
			acknowledgedAt := parsed.timestamp
			prior, ok, err := s.ackTimeLocked(recipient, parsed.id)
			if err != nil {
				return deleted, fmt.Errorf("read acknowledgement tombstone: %w", err)
			}
			if ok && prior > acknowledgedAt {
				acknowledgedAt = prior
			}
			if err := s.putAckTombstoneLocked(recipient, parsed.id, acknowledgedAt); err != nil {
				return deleted, fmt.Errorf("store acknowledgement tombstone: %w", err)
			}
		}
	}
	return deleted, nil
}
