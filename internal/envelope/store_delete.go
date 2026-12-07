package envelope

import (
	"errors"
	"fmt"

	"github.com/syndtr/goleveldb/leveldb"
)

// Delete removes an envelope by topic and key from both durable and ephemeral
// storage. Returns whether anything was deleted.
func (s *Store) Delete(topic, key string) (bool, error) {
	if topic == "" || key == "" {
		return false, fmt.Errorf("topic and key required")
	}

	deleted := false
	durableKey := durablePrimaryKey(topic, key)
	if ok, err := s.db.Has(durableKey, nil); err != nil {
		return false, fmt.Errorf("check durable envelope: %w", err)
	} else if ok {
		data, getErr := s.db.Get(durableKey, nil)
		if getErr != nil {
			return false, fmt.Errorf("read durable envelope: %w", getErr)
		}
		env, _ := UnmarshalEnvelope(data)
		if err := s.deleteDurable(durableKey, env); err != nil {
			return false, fmt.Errorf("delete durable envelope: %w", err)
		}
		deleted = true
	}

	s.mu.Lock()
	if env, ok := s.ephemeral[key]; ok {
		s.removeEphemeralLocked(key, env)
		deleted = true
	}
	s.mu.Unlock()

	return deleted, nil
}

func (s *Store) deleteDurable(primary []byte, env *Envelope) error {
	s.durableMu.Lock()
	defer s.durableMu.Unlock()
	data, err := s.db.Get(primary, nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if stored, unmarshalErr := UnmarshalEnvelope(data); unmarshalErr == nil {
		env = stored
	}
	return s.deleteDurableLocked(primary, env)
}
