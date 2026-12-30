package api

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/BSVanon/Anvil/internal/errclass"
)

// brc105PrefixSweepEvery is how often the store checks its journal for the
// lines of expired prefixes.
const brc105PrefixSweepEvery = brc105PrefixTTL / 3

func (s *brc105PrefixStore) keptClaim(entry brc105PrefixEntry) bool {
	return entry.used && s.recoveries != nil && s.recoveries.keeps(entry.txid)
}

// Expired challenges cannot be claimed afresh. A claim with a recovery
// record stays available to authenticate a retry after the wallet scan.
func (s *brc105PrefixStore) pruneExpired(now time.Time) (retained int) {
	for prefix, entry := range s.entries {
		if !now.Before(entry.expires) {
			if s.keptClaim(entry) {
				retained++
				continue
			}
			delete(s.entries, prefix)
			s.dirty = true
		}
	}
	return retained
}

// compactStale rewrites the journal, with its atomic rename and directory
// sync, when it still holds the line of an expired prefix: the identity tag
// of an expired challenge leaves the disk at startup and from the sweep
// timer, not only when later traffic happens to compact. Live prefixes keep
// their records, so their identity binding (BRC-105 6.2) holds.
func (s *brc105PrefixStore) compactStale() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unavailable || s.file == nil {
		return nil
	}
	now := s.now()
	stale := s.dirty
	for _, entry := range s.entries {
		if !now.Before(entry.expires) && !s.keptClaim(entry) {
			stale = true
		}
	}
	if !stale {
		return nil
	}
	if err := s.compactLocked(now); err != nil {
		// Never makes the store unavailable: the journal is unchanged, so the
		// next tick retries and paid requests are still served meanwhile.
		if s.log != nil {
			s.log.Warn("BRC-105 prefix journal compaction failed; it is retried on the next tick", "error_class", errclass.ErrorClass(err))
		}
		return fmt.Errorf("compact BRC-105 prefix store: %w", err)
	}
	return nil
}

// ready reports whether the store can take writes, without writing anything.
func (s *brc105PrefixStore) ready() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unavailable || s.file == nil {
		return errBRC105PrefixUnavailable
	}
	return nil
}

// hasIssueCapacity checks the global cap on unexpired prefixes used by
// issueBound. Settlement of an issued prefix doesn't need another slot.
func (s *brc105PrefixStore) hasIssueCapacity() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.entries) < brc105PrefixCapacity {
		return true
	}
	now := s.now()
	live := 0
	for _, entry := range s.entries {
		if now.Before(entry.expires) {
			live++
		}
	}
	return live < brc105PrefixCapacity
}

// startSweep runs compactStale every interval until close.
func (s *brc105PrefixStore) startSweep(interval time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stop != nil || s.file == nil {
		return
	}
	s.stop, s.done = make(chan struct{}), make(chan struct{})
	go func(stop, done chan struct{}) {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				_ = s.compactStale()
			}
		}
	}(s.stop, s.done)
}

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
	stop, done := s.stop, s.done
	s.stop, s.done = nil, nil
	s.mu.Unlock()
	if stop != nil {
		close(stop)
		<-done
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.file == nil {
		return nil
	}
	err := s.file.Close()
	s.file = nil
	return err
}
