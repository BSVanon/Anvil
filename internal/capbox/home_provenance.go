package capbox

import (
	"encoding/json"
	"errors"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/syndtr/goleveldb/leveldb"
)

func (s *Store) mergeExistingSetupFloor(existing *record, exists bool, deleted homeDeleteRecord, hadDelete bool,
	incoming envelope.EgressFloor,
) (envelope.EgressFloor, error) {
	merged := incoming
	if exists {
		merged = mergeStoredHomeFloor(merged, storedHomeFloor(existing.HomeFloor))
	}
	if hadDelete {
		merged = mergeStoredHomeFloor(merged, storedHomeFloor(deleted.HomeFloor))
	}
	batch := new(leveldb.Batch)
	changed := false
	if exists && storedHomeFloor(existing.HomeFloor) != merged {
		existing.HomeFloor = homeFloorPointer(merged)
		raw, err := json.Marshal(existing)
		if err != nil {
			return merged, err
		}
		batch.Put(boxKey(existing.ID), raw)
		changed = true
	}
	if hadDelete && storedHomeFloor(deleted.HomeFloor) != merged {
		deleted.HomeFloor = homeFloorPointer(merged)
		if err := putHomeDelete(batch, deleted); err != nil {
			return merged, err
		}
		changed = true
	}
	if changed {
		return merged, s.db.Write(batch, nil)
	}
	return merged, nil
}

func (s *Store) mergeStoredPostFloor(key []byte, post *storedPost, incoming envelope.EgressFloor) error {
	merged := mergeStoredHomeFloor(storedHomeFloor(post.HomeFloor), incoming)
	if storedHomeFloor(post.HomeFloor) == merged {
		return nil
	}
	post.HomeFloor = homeFloorPointer(merged)
	raw, err := json.Marshal(post)
	if err != nil {
		return err
	}
	return s.db.Put(key, raw, nil)
}

func (s *Store) mergeHomePostDeleteFloor(key []byte, incoming envelope.EgressFloor) (homePostDelete, bool, error) {
	raw, err := s.db.Get(key, nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return homePostDelete{}, false, nil
	}
	if err != nil {
		return homePostDelete{}, false, err
	}
	var tomb homePostDelete
	if json.Unmarshal(raw, &tomb) != nil {
		return homePostDelete{}, true, ErrInvalidOption
	}
	merged := mergeStoredHomeFloor(storedHomeFloor(tomb.HomeFloor), incoming)
	if storedHomeFloor(tomb.HomeFloor) == merged {
		return tomb, true, nil
	}
	tomb.HomeFloor = homeFloorPointer(merged)
	raw, err = json.Marshal(tomb)
	if err != nil {
		return homePostDelete{}, true, err
	}
	return tomb, true, s.db.Put(key, raw, nil)
}
