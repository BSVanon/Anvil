package channels

import "errors"

// UpdateFrom is Update for a caller that already holds the record it read with
// Get: when loaded is that read of the channel's current version, its payload
// is reused and the record's file is not read a second time (MF-CH3). A loaded
// record of any older version, or none, falls back to the file.
func (s *Store) UpdateFrom(channelID string, loaded *Record, change func(*Record) error) (*Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, unavailable := s.poisoned[channelID]; unavailable {
		return nil, coded(CodeUnavailable, errors.New("channel durability is uncertain until restart"))
	}
	current, ok := s.records[channelID]
	if !ok {
		return nil, coded(CodeUnknownChannel, errors.New("channel not found"))
	}
	next := cloneRecord(current)
	if !adoptLoadedPayload(next, loaded) {
		if err := s.loadBEEFs(next); err != nil {
			return nil, s.poisonLocked(channelID, poisonWrite, err)
		}
	}
	if err := change(next); err != nil {
		return nil, err
	}
	s.nextGen++
	next.payloadGen = s.nextGen
	if err := validateRecord(next); err != nil {
		return nil, err
	}
	if err := s.writeLocked(next); err != nil {
		return nil, s.poisonLocked(channelID, poisonWrite, err)
	}
	s.records[channelID] = stripped(next)
	return next, nil
}

// adoptLoadedPayload copies loaded's BEEFs into next when loaded is the same
// version of the record that next was cloned from, and says whether it did.
func adoptLoadedPayload(next, loaded *Record) bool {
	if loaded == nil || loaded.ChannelID != next.ChannelID || loaded.payloadGen != next.payloadGen ||
		next.depositOnDisk != (len(loaded.DepositBEEF) != 0) ||
		next.confirmationOnDisk != (len(loaded.ConfirmationBEEF) != 0) ||
		next.closeOnDisk != (len(loaded.CloseBEEF) != 0) {
		return false
	}
	next.DepositBEEF, next.ConfirmationBEEF, next.CloseBEEF = loaded.DepositBEEF, loaded.ConfirmationBEEF, loaded.CloseBEEF
	next.depositOnDisk, next.confirmationOnDisk, next.closeOnDisk = false, false, false
	return true
}
