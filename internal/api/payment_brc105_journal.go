package api

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
)

func (s *brc105PrefixStore) prepareWriteLocked() error {
	if s.unavailable || s.file == nil {
		return errBRC105PrefixUnavailable
	}
	if err := s.flushPendingLocked(); err != nil {
		return fmt.Errorf("%w: pending release", errBRC105PrefixUnavailable)
	}
	return nil
}

func (s *brc105PrefixStore) flushPendingLocked() error {
	for prefix, txid := range s.pending {
		entry, ok := s.entries[prefix]
		if !ok || !entry.used || entry.txid != txid {
			s.unavailable = true
			return errBRC105PrefixUnavailable
		}
		if err := s.appendLocked(brc105PrefixRecord{Op: "release", Prefix: prefix, TxID: txid}); err != nil {
			return err
		}
		entry.used, entry.txid = false, ""
		s.entries[prefix] = entry
		delete(s.pending, prefix)
	}
	return nil
}

func (s *brc105PrefixStore) appendLocked(rec brc105PrefixRecord) error {
	if s.unavailable || s.file == nil {
		return errBRC105PrefixUnavailable
	}
	payload, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	line := hex.EncodeToString(crc32Bytes(payload)) + " " + string(payload) + "\n"
	if s.appends >= brc105CompactAppends || s.fileBytes+int64(len(line)) > brc105CompactBytes {
		if err := s.compactLocked(s.now()); err != nil {
			return fmt.Errorf("compact BRC-105 prefix store: %w", err)
		}
	}
	offset := s.fileBytes
	n, writeErr := s.file.WriteString(line)
	if writeErr != nil || n != len(line) {
		if writeErr == nil {
			writeErr = io.ErrShortWrite
		}
		if n > 0 {
			if rollbackErr := s.rollbackAppendLocked(offset); rollbackErr != nil {
				return fmt.Errorf("append BRC-105 prefix record: %v; rollback: %w", writeErr, rollbackErr)
			}
		}
		return fmt.Errorf("append BRC-105 prefix record: %w", writeErr)
	}
	if err := s.syncFile(); err != nil {
		if rollbackErr := s.rollbackAppendLocked(offset); rollbackErr != nil {
			return fmt.Errorf("sync BRC-105 prefix record: %v; rollback: %w", err, rollbackErr)
		}
		return fmt.Errorf("sync BRC-105 prefix record: %w", err)
	}
	s.appends++
	s.fileBytes += int64(len(line))
	return nil
}

func (s *brc105PrefixStore) rollbackAppendLocked(offset int64) error {
	if err := s.file.Truncate(offset); err != nil {
		s.unavailable = true
		return errBRC105PrefixUnavailable
	}
	if _, err := s.file.Seek(0, io.SeekEnd); err != nil {
		s.unavailable = true
		return errBRC105PrefixUnavailable
	}
	if err := s.syncFile(); err != nil {
		s.unavailable = true
		return errBRC105PrefixUnavailable
	}
	return nil
}

func (s *brc105PrefixStore) close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.file == nil {
		return nil
	}
	err := s.file.Close()
	s.file = nil
	return err
}
