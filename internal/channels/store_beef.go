package channels

import (
	"fmt"
	"os"
	"path/filepath"
)

// Memory holds channel metadata only (CH2-P7). A deposit BEEF and its
// confirmation proof can each approach channels.max_beef_bytes, and holding
// every channel's pair in RAM would not scale; they live in the record's file
// and are read when a caller needs the whole record.

// stripped returns a copy of record for the in-memory map: the BEEFs are
// dropped and two flags remember that the file holds them.
func stripped(record *Record) *Record {
	out := cloneRecord(record)
	out.depositOnDisk = len(record.DepositBEEF) != 0
	out.confirmationOnDisk = len(record.ConfirmationBEEF) != 0
	out.closeOnDisk = len(record.CloseBEEF) != 0
	out.DepositBEEF = nil
	out.ConfirmationBEEF = nil
	out.CloseBEEF = nil
	return out
}

// loadBEEFs fills a stripped copy's BEEFs from the record's file. The
// metadata stays the memory view, which is the compare-and-swap authority;
// only the two payload fields come from disk.
func (s *Store) loadBEEFs(record *Record) error {
	if record == nil || (!record.depositOnDisk && !record.confirmationOnDisk && !record.closeOnDisk) {
		return nil
	}
	if s.readHook != nil {
		s.readHook()
	}
	raw, err := os.ReadFile(filepath.Join(s.dir, record.ChannelID+".json"))
	if err != nil {
		return fmt.Errorf("read channel record payload: %w", err)
	}
	var durable Record
	if err := decodeStoredRecord(raw, &durable); err != nil {
		return fmt.Errorf("decode channel record payload: %w", err)
	}
	if durable.ChannelID != record.ChannelID {
		return fmt.Errorf("channel record payload names another channel")
	}
	if (record.depositOnDisk && len(durable.DepositBEEF) == 0) || (record.confirmationOnDisk && len(durable.ConfirmationBEEF) == 0) || (record.closeOnDisk && len(durable.CloseBEEF) == 0) {
		return fmt.Errorf("channel record payload is missing a stored BEEF")
	}
	record.DepositBEEF = durable.DepositBEEF
	record.ConfirmationBEEF = durable.ConfirmationBEEF
	record.CloseBEEF = durable.CloseBEEF
	record.depositOnDisk, record.confirmationOnDisk, record.closeOnDisk = false, false, false
	return nil
}
