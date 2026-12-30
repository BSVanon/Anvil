package storage

import "time"

// OwedLookupFailure tracks consecutive errors for one outpoint and service.
type OwedLookupFailure struct {
	AbandonedLookup
	First time.Time `json:"first"`
	Count int       `json:"count"`
}

// SaveOwedLookupFailures updates the attempt history alongside any
// abandonments recorded during the replay.
func (s *Storage) SaveOwedLookupFailures(pair OwedPair, failures []OwedLookupFailure) error {
	s.insertMu.Lock()
	defer s.insertMu.Unlock()
	record, err := s.ReadOwed(pair)
	if err != nil || record == nil {
		return err
	}
	record.Failures = failures
	body, err := marshalOwedRecord(*record)
	if err != nil {
		return err
	}
	return s.db.Put(owedKey(pair.Topic, &pair.Txid), body, nil)
}
