package api

import (
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/fsutil"
	"github.com/BSVanon/Anvil/internal/storage"
)

func (s *paidResultStore) load(dataDir string, now time.Time) error {
	s.loadedAt = now
	s.unindexed = make(map[string]struct{})
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	if err := fsutil.SyncDir(dataDir); err != nil {
		return err
	}
	files, err := os.ReadDir(s.dir)
	if err != nil {
		return err
	}
	for _, file := range files {
		name := file.Name()
		key, isRecord := strings.CutSuffix(name, ".json")
		if isRecord && len(key) == 64 {
			if _, err := hex.DecodeString(key); err == nil {
				s.indexRecordLocked(key, now)
				continue
			}
		}
		if strings.HasPrefix(name, ".result-") {
			if err := os.Remove(filepath.Join(s.dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				s.logger.Warn("Temporary paid result could not be removed")
			}
		}
	}
	if err := fsutil.SyncDir(s.dir); err != nil {
		s.logger.Warn("Paid result deletion could not be synced")
	}
	return nil
}

// Unreadable records stay in place for the next maintenance tick. The
// retirement index is incomplete until all these records are accounted for.
func (s *paidResultStore) indexRecordLocked(key string, now time.Time) {
	name := key + ".json"
	result, size, err := s.read(name)
	if errors.Is(err, os.ErrNotExist) {
		delete(s.unindexed, key)
		return
	}
	if err == nil {
		deadline := now.Add(min(result.Expires.Sub(now), s.loadedAt.Add(result.Window).Sub(now)))
		if now.Before(deadline) && len(s.entries) < s.maxCount && size <= s.maxBytes-s.bytes {
			id := result.uploadID()
			entry := paidResultEntry{expires: deadline, size: size, reservationID: id, restorePending: id != ""}
			s.entries[key] = entry
			s.bytes += size
		} else {
			err = os.Remove(filepath.Join(s.dir, name))
		}
		if err == nil || errors.Is(err, os.ErrNotExist) {
			delete(s.unindexed, key)
			return
		}
	}
	s.isolateRecordLocked(key)
}

func (s *paidResultStore) isolateRecordLocked(key string) {
	if _, known := s.unindexed[key]; !known {
		s.unindexed[key] = struct{}{}
		s.logger.Warn("Paid result could not be indexed")
	}
}

func (s *paidResultStore) restoreUploads(store *storage.Store) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.uploads = store
	s.restoreUploadsLocked()
	s.pruneLocked(s.now())
	s.pruneRetiredUploadsLocked()
}

func (s *paidResultStore) restoreUploadsLocked() {
	if s.uploads == nil {
		return
	}
	opts := s.uploads.Options()
	window := time.Duration(opts.UploadWindowMinutes) * time.Minute
	for key, entry := range s.entries {
		if !entry.restorePending {
			continue
		}
		result, _, err := s.read(key + ".json")
		if err != nil {
			s.isolateRecordLocked(key)
			delete(s.entries, key)
			s.bytes -= entry.size
			continue
		}
		// Read both clocks after the file read. Sampling storage first keeps
		// its hold from gaining time between the two samples.
		storageNow, now := opts.Now(), s.now()
		s.entries[key] = s.restoreUploadLocked(key, entry, result, now, storageNow, window)
	}
}

func (s *paidResultStore) restoreUploadLocked(key string, entry paidResultEntry, result paidResult, now, storageNow time.Time, window time.Duration) paidResultEntry {
	entry.reservationID = result.uploadID()
	limit := s.loadedAt.Add(min(result.Window, window))
	// Enforce the in-process cap and its wall-clock value, which is what
	// survives serialization. Reapplying a monotonic duration to a later
	// clock sample can otherwise put the persisted deadline past the cap.
	remaining := min(entry.expires.Sub(now), result.Expires.Sub(now), limit.Sub(now), limit.Round(0).Sub(now))
	rewriteHold := false
	if result.Reservation != nil {
		remaining = min(remaining, result.Reservation.Expires.Sub(storageNow))
		if limit := storageNow.Add(remaining); limit.Before(result.Reservation.Expires) {
			result.Reservation.Expires = limit
			rewriteHold = true
		}
	}
	entry.expires = now.Add(remaining)
	// Persist the cap before looking up the hold. A storage error must not
	// let a restart grant the original deadlines again.
	if entry.expires.Before(result.Expires) || window < result.Window || rewriteHold {
		result.Expires = entry.expires
		result.Window = min(result.Window, window)
		var err error
		entry, err = s.rewriteLocked(key, entry, result)
		entry.restoreNeedsSync = err != nil
		if err != nil {
			s.logger.Warn("Paid upload result deadline could not be synced")
			return entry
		}
	} else if entry.restoreNeedsSync {
		// A previous rewrite may have renamed the file before sync failed.
		if fsutil.SyncDir(s.dir) != nil {
			return entry
		}
		entry.restoreNeedsSync = false
	}
	if remaining <= 0 {
		return entry
	}
	if result.Reservation != nil {
		used, err := s.uploads.RestorePaidUpload(*result.Reservation)
		if err != nil {
			s.logger.Warn("Paid upload reservation could not be restored")
			return entry
		}
		if used {
			result.RetiredUploadID = entry.reservationID
			result.Reservation = nil
			entry, err = s.rewriteLocked(key, entry, result)
			if err != nil {
				entry.restoreNeedsSync = true
				s.logger.Warn("Paid upload retirement could not be synced")
				return entry
			}
		}
	}
	entry.restorePending = false
	return entry
}
