package api

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/fsutil"
	"github.com/BSVanon/Anvil/internal/storage"
)

const (
	paidResultDir            = "paid-results"
	paidResultMaxCount       = 4096
	paidResultMaxBytes       = 16 << 20
	paidResultMaxRecordBytes = 32 << 10
	paidResultPruneInterval  = time.Minute
)

type paidResultEntry struct {
	expires            time.Time
	size               int
	reservationPending bool
	reservationID      string
}

// Only the size and TTL index live in memory. The results can hold signed
// upload links, so they stay in a private directory and out of log fields.
type paidResultStore struct {
	dir         string
	logger      *slog.Logger
	mu          sync.Mutex
	entries     map[string]paidResultEntry
	bytes       int
	maxCount    int
	maxBytes    int
	loadedAt    time.Time
	now         func() time.Time
	uploads     *storage.Store
	stop        context.CancelFunc
	done        chan struct{}
	writeRecord func(string, []byte) (bool, error)
}

func openPaidResults(dataDir string, logger *slog.Logger) *paidResultStore {
	if dataDir == "" {
		return nil
	}
	s := &paidResultStore{
		dir: filepath.Join(dataDir, paidResultDir), logger: logger,
		entries: make(map[string]paidResultEntry), maxCount: paidResultMaxCount, maxBytes: paidResultMaxBytes,
		now: time.Now,
	}
	if err := s.load(dataDir, s.now()); err != nil {
		logger.Warn("Paid result store unavailable")
		return nil
	}
	s.writeRecord = s.write
	return s
}

func (s *paidResultStore) start() {
	if s == nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.stop, s.done = cancel, make(chan struct{})
	go func() {
		defer close(s.done)
		ticker := time.NewTicker(paidResultPruneInterval)
		defer ticker.Stop()
		s.maintain(ctx, ticker.C)
	}()
}

func (s *paidResultStore) maintain(ctx context.Context, ticks <-chan time.Time) {
	for {
		select {
		case <-ctx.Done():
			return
		case now, ok := <-ticks:
			if !ok {
				return
			}
			s.prune(now)
		}
	}
}

func (s *paidResultStore) close() {
	if s != nil && s.stop != nil {
		s.stop()
		<-s.done
	}
}

func (s *paidResultStore) load(dataDir string, now time.Time) error {
	s.loadedAt = now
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
	cleaned := false
	for _, file := range files {
		name := file.Name()
		key, isRecord := strings.CutSuffix(name, ".json")
		_, keyErr := hex.DecodeString(key)
		if isRecord && keyErr == nil && len(key) == 64 {
			result, size, err := s.read(name)
			remaining := min(result.Expires.Sub(now), result.Window)
			if err == nil && remaining > 0 && len(s.entries) < s.maxCount && size <= s.maxBytes-s.bytes {
				entry := paidResultEntry{
					expires: now.Add(remaining), size: size, reservationPending: result.Reservation != nil,
					reservationID: result.RetiredUploadID,
				}
				if result.Reservation != nil {
					entry.reservationID = result.Reservation.ID
				}
				s.entries[key] = entry
				s.bytes += size
				continue
			}
			if err != nil && !errors.Is(err, errInvalidPaidResult) {
				return err
			}
		} else if !strings.HasPrefix(name, ".result-") {
			continue
		}
		if err := os.Remove(filepath.Join(s.dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		cleaned = true
	}
	if cleaned {
		return fsutil.SyncDir(s.dir)
	}
	return nil
}

var errInvalidPaidResult = errors.New("invalid paid result")

func (s *paidResultStore) read(name string) (paidResult, int, error) {
	var result paidResult
	f, err := os.Open(filepath.Join(s.dir, name))
	if err != nil {
		return result, 0, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, paidResultMaxRecordBytes+1))
	if err != nil {
		return result, 0, err
	}
	if len(data) > paidResultMaxRecordBytes || json.Unmarshal(data, &result) != nil ||
		len(result.TxID) != 64 || result.Window <= 0 || result.Status < http.StatusOK || result.Status >= http.StatusMultipleChoices {
		return paidResult{}, 0, errInvalidPaidResult
	}
	return result, len(data), nil
}

func (s *paidResultStore) find(key, txid string, binding paidResultBinding) (paidResult, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[key]
	if !ok || entry.reservationPending || !s.now().Before(entry.expires) {
		return paidResult{}, false
	}
	result, _, err := s.read(key + ".json")
	if err != nil {
		s.logger.Warn("Paid result could not be read")
		return paidResult{}, false
	}
	match := s.now().Before(entry.expires) && result.TxID == txid && result.Binding.Method == binding.Method &&
		result.Binding.Path == binding.Path && result.Binding.Body == binding.Body &&
		(result.Binding.Identity == [32]byte{} || result.Binding.Identity == binding.Identity)
	return result, match
}

func (s *paidResultStore) save(key string, result paidResult, deadline time.Time) {
	data, err := json.Marshal(result)
	if err != nil || len(data) > paidResultMaxRecordBytes {
		s.logger.Warn("Paid result exceeds the record limit")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.pruneLocked(now)
	if !now.Before(deadline) {
		return
	}
	if len(s.entries) >= s.maxCount || len(data) > s.maxBytes-s.bytes {
		s.logger.Warn("Paid result store full")
		return
	}
	if _, exists := s.entries[key]; exists {
		return
	}
	committed, err := s.writeRecord(key+".json", data)
	if committed {
		entry := paidResultEntry{expires: deadline, size: len(data)}
		if result.Reservation != nil {
			entry.reservationID = result.Reservation.ID
		}
		s.entries[key] = entry
		s.bytes += len(data)
	}
	if err != nil {
		s.logger.Warn("Paid result could not be written durably")
	}
}

func (s *paidResultStore) restoreUploads(store *storage.Store) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.uploads = store
	opts := store.Options()
	window := time.Duration(opts.UploadWindowMinutes) * time.Minute
	for key, entry := range s.entries {
		if !entry.reservationPending {
			continue
		}
		if limit := s.loadedAt.Add(window); limit.Before(entry.expires) {
			entry.expires = limit
		}
		result, _, err := s.read(key + ".json")
		if err != nil || result.Reservation == nil {
			s.logger.Warn("Paid upload reservation could not be read")
			continue
		}
		now := s.now()
		storageNow := opts.Now()
		remaining := min(entry.expires.Sub(now), result.Reservation.Expires.Sub(storageNow))
		if remaining <= 0 {
			entry.expires = now
		} else {
			reservation := *result.Reservation
			reservation.Expires = storageNow.Add(remaining)
			used, err := store.RestorePaidUpload(reservation)
			if err != nil {
				s.logger.Warn("Paid upload reservation could not be restored")
				continue
			}
			entry.expires = now.Add(remaining)
			if used {
				entry = s.clearUploadLocked(key, entry, result)
			}
		}
		entry.reservationPending = false
		s.entries[key] = entry
	}
	s.pruneLocked(s.now())
	s.pruneRetiredUploadsLocked()
}

func (s *paidResultStore) consumeUpload(id string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, entry := range s.entries {
		if entry.reservationID != id {
			continue
		}
		result, _, err := s.read(key + ".json")
		if err != nil {
			s.logger.Warn("Paid upload reservation could not be read")
			return
		}
		if result.Reservation == nil {
			return
		}
		s.entries[key] = s.clearUploadLocked(key, entry, result)
		return
	}
}

// Keep the reply replayable after PUT while retiring the space hold, even
// if the object is later removed. Startup also checks for a committed object
// in case the process stopped before replacing the record.
func (s *paidResultStore) clearUploadLocked(key string, entry paidResultEntry, result paidResult) paidResultEntry {
	result.RetiredUploadID = entry.reservationID
	result.Reservation = nil
	data, err := json.Marshal(result)
	if err != nil {
		s.logger.Warn("Paid upload reservation could not be cleared")
		return entry
	}
	committed, err := s.writeRecord(key+".json", data)
	if committed {
		s.bytes += len(data) - entry.size
		entry.size = len(data)
	}
	if err != nil {
		s.logger.Warn("Paid upload reservation removal could not be synced")
	}
	return entry
}

func (s *paidResultStore) write(name string, data []byte) (bool, error) {
	f, err := os.CreateTemp(s.dir, ".result-*")
	if err != nil {
		return false, err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(data)
	syncErr := f.Sync()
	if err := errors.Join(writeErr, syncErr, f.Close()); err != nil {
		return false, err
	}
	if err := os.Rename(f.Name(), filepath.Join(s.dir, name)); err != nil {
		return false, err
	}
	return true, fsutil.SyncDir(s.dir)
}

func (s *paidResultStore) prune(now time.Time) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(now)
	s.pruneRetiredUploadsLocked()
}

func (s *paidResultStore) pruneRetiredUploadsLocked() {
	if s.uploads == nil {
		return
	}
	// Persist deletions before forgetting the markers a surviving file needs.
	if fsutil.SyncDir(s.dir) != nil {
		return
	}
	live := make(map[string]struct{})
	for _, entry := range s.entries {
		if entry.reservationID != "" {
			live[entry.reservationID] = struct{}{}
		}
	}
	if err := s.uploads.PrunePaidUploadRetirements(live); err != nil {
		s.logger.Warn("Retired paid upload reservations could not be pruned")
	}
}

func (s *paidResultStore) pruneLocked(now time.Time) {
	cleaned := false
	for key, entry := range s.entries {
		if now.Before(entry.expires) {
			continue
		}
		err := os.Remove(filepath.Join(s.dir, key+".json"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			s.logger.Warn("Expired paid result could not be removed")
			continue
		}
		delete(s.entries, key)
		s.bytes -= entry.size
		cleaned = true
	}
	if cleaned && fsutil.SyncDir(s.dir) != nil {
		s.logger.Warn("Paid result deletion could not be synced")
	}
}
