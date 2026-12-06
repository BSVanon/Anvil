package messaging

import (
	"errors"

	"github.com/syndtr/goleveldb/leveldb"
)

// HomeMessageCopyByID returns the exact stored copy used by named-home
// replication. It never exposes data outside the internal transport path.
func (s *Store) HomeMessageCopyByID(recipient, messageID string) (HomeMessageCopy, bool, error) {
	recipient, err := normalizeRecipient(recipient)
	if err != nil || ValidateClientMessageID(messageID) != nil {
		return HomeMessageCopy{}, false, err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	primaries, err := s.primariesForIDLocked(recipient, messageID)
	if err != nil {
		return HomeMessageCopy{}, false, err
	}
	for _, primary := range primaries {
		raw, err := s.db.Get(primary, nil)
		if errors.Is(err, leveldb.ErrNotFound) {
			continue
		}
		if err != nil {
			return HomeMessageCopy{}, false, err
		}
		record, err := decodeRecord(raw)
		if err != nil {
			return HomeMessageCopy{}, false, err
		}
		return HomeMessageCopy{
			Message: record.Message, AttestedBy: record.AttestedBy, EgressFloor: record.EgressFloor,
			Toll: record.Toll,
		}, true, nil
	}
	return HomeMessageCopy{}, false, nil
}
