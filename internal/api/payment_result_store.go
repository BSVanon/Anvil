package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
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
	expires          time.Time
	size             int
	restorePending   bool
	restoreNeedsSync bool
	reservationID    string
}

// The results can hold signed upload links, so they stay in a private
// directory and out of log fields.
type paidResultStore struct {
	dir         string
	logger      *slog.Logger
	mu          sync.Mutex
	entries     map[string]paidResultEntry
	inFlight    map[string]*paidResultInFlight
	unindexed   map[string]struct{}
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

var errInvalidPaidResult = errors.New("invalid paid result")

const paidResultDigestField = `,"ContentTypeDigest":`

// The base limits count the result without the digest member. At most 32
// three-digit values, 31 commas and two brackets are added on disk.
const paidResultMaxDigestBytes = len(paidResultDigestField) + 32*3 + 31 + 2

func paidResultSize(data []byte, result paidResult) int {
	size := len(data)
	if digest := result.Binding.ContentTypeDigest; digest != nil {
		encoded, _ := json.Marshal(digest)
		size -= len(paidResultDigestField) + len(encoded)
	}
	return size
}

func (s *paidResultStore) read(name string) (paidResult, int, error) {
	var result paidResult
	path := filepath.Join(s.dir, name)
	info, err := os.Lstat(path)
	if err != nil {
		return result, 0, err
	}
	if !info.Mode().IsRegular() {
		return result, 0, errInvalidPaidResult
	}
	f, err := os.Open(path)
	if err != nil {
		return result, 0, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, int64(paidResultMaxRecordBytes+paidResultMaxDigestBytes+1)))
	if err != nil {
		return result, 0, err
	}
	if len(data) > paidResultMaxRecordBytes+paidResultMaxDigestBytes || json.Unmarshal(data, &result) != nil || !result.validRecord() {
		return paidResult{}, 0, errInvalidPaidResult
	}
	size := paidResultSize(data, result)
	if size > paidResultMaxRecordBytes {
		return paidResult{}, 0, errInvalidPaidResult
	}
	return result, size, nil
}

func (result paidResult) validRecord() bool {
	if len(result.TxID) != 64 || result.Window <= 0 || result.Expires.IsZero() ||
		result.Status < http.StatusOK || result.Status >= http.StatusMultipleChoices {
		return false
	}
	if result.Reservation != nil {
		return result.RetiredUploadID == "" && result.Reservation.ValidPaidUpload()
	}
	return result.RetiredUploadID == "" || storage.ValidObjectID(result.RetiredUploadID)
}

func (result paidResult) uploadID() string {
	if result.Reservation != nil {
		return result.Reservation.ID
	}
	return result.RetiredUploadID
}

// A type mismatch on an otherwise matching live credential returns its record with match false.
func (s *paidResultStore) find(key, txid string, binding paidResultBinding) (paidResult, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.findLocked(key, txid, binding)
}

func (s *paidResultStore) findLocked(key, txid string, binding paidResultBinding) (paidResult, bool) {
	entry, ok := s.entries[key]
	if !ok || !s.now().Before(entry.expires) {
		return paidResult{}, false
	}
	result, _, err := s.read(key + ".json")
	if err != nil {
		s.logger.Warn("Paid result could not be read")
		return paidResult{}, false
	}
	if !s.now().Before(entry.expires) {
		return paidResult{}, false
	}
	want := result.Binding
	if result.TxID != txid || want.Method != binding.Method || want.Path != binding.Path || want.Body != binding.Body ||
		(want.Identity != [32]byte{} && want.Identity != binding.Identity) {
		return paidResult{}, false
	}
	if want.ContentTypeDigest != nil && (binding.ContentTypeDigest == nil || *want.ContentTypeDigest != *binding.ContentTypeDigest) {
		return result, false
	}
	if entry.restorePending {
		return paidResult{}, false
	}
	return result, true
}

func (s *paidResultStore) save(key string, result paidResult, deadline time.Time) {
	if !result.validRecord() {
		s.logger.Warn("Invalid paid result could not be saved")
		return
	}
	data, err := json.Marshal(result)
	size := paidResultSize(data, result)
	if err != nil || size > paidResultMaxRecordBytes {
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
	// Leave room for files the index is waiting to read again.
	if len(s.entries)+len(s.unindexed) >= s.maxCount ||
		size > s.maxBytes-s.bytes-len(s.unindexed)*paidResultMaxRecordBytes {
		s.logger.Warn("Paid result store full")
		return
	}
	if _, exists := s.entries[key]; exists {
		return
	}
	if _, unresolved := s.unindexed[key]; unresolved {
		return
	}
	committed, err := s.writeRecord(key+".json", data)
	if committed {
		entry := paidResultEntry{expires: deadline, size: size, reservationID: result.uploadID()}
		s.entries[key] = entry
		s.bytes += size
	}
	if err != nil {
		s.logger.Warn("Paid result could not be written durably")
	}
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
	entry, err := s.rewriteLocked(key, entry, result)
	if err != nil {
		s.logger.Warn("Paid upload reservation removal could not be synced")
	}
	return entry
}

func (s *paidResultStore) rewriteLocked(key string, entry paidResultEntry, result paidResult) (paidResultEntry, error) {
	data, err := json.Marshal(result)
	if err != nil {
		return entry, err
	}
	committed, err := s.writeRecord(key+".json", data)
	if committed {
		size := paidResultSize(data, result)
		s.bytes += size - entry.size
		entry.size = size
	}
	return entry, err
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
	for key := range s.unindexed {
		s.indexRecordLocked(key, now)
	}
	s.restoreUploadsLocked()
	s.pruneLocked(s.now())
	s.pruneRetiredUploadsLocked()
}

func (s *paidResultStore) pruneRetiredUploadsLocked() {
	if s.uploads == nil || len(s.unindexed) != 0 {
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
