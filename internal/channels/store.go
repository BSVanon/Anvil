package channels

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

type Store struct {
	mu           sync.RWMutex
	dir          string
	records      map[string]*Record
	poisoned     map[string]poisonKind
	logger       *slog.Logger
	writeFailure func() error
	syncFailure  func() error
}

// poisonKind says which durable step left a channel's state uncertain. After a
// failed write the file may be ahead of memory, so the record is kept whole
// until a restart reloads it; after a failed delete the file is already gone
// and only the directory sync is owed, so the delete may be retried.
type poisonKind uint8

const (
	poisonWrite poisonKind = iota + 1
	poisonDelete
)

type admissionRecord struct {
	ChannelID            string
	PayerIdentityKey     string
	State                string
	OpenedAt             int64
	RefundLockTime       uint32
	Confirmed            bool
	LastSequence         uint64
	KeptProof            bool
	CloseDueHeight       uint32
	ReturnMarked         bool
	EarningsInserted     bool
	EarningsRefused      bool
	CloseConfirmedHeight uint32
}

func OpenStore(dataDir string) (*Store, error) {
	if strings.TrimSpace(dataDir) == "" {
		return nil, fmt.Errorf("channels data directory is empty")
	}
	dir := filepath.Join(dataDir, "channels")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create channel store: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, fmt.Errorf("protect channel store: %w", err)
	}
	s := &Store{dir: dir, records: make(map[string]*Record), poisoned: make(map[string]poisonKind)}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read channel store: %w", err)
	}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			return nil, fmt.Errorf("channel store contains a non-regular record %q", entry.Name())
		}
		raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, fmt.Errorf("read channel record %q: %w", entry.Name(), err)
		}
		var record Record
		if err := decodeStoredRecord(raw, &record); err != nil {
			return nil, fmt.Errorf("corrupt channel record %q: %w", entry.Name(), err)
		}
		if err := validateRecord(&record); err != nil {
			return nil, fmt.Errorf("corrupt channel record %q: %w", entry.Name(), err)
		}
		if entry.Name() != record.ChannelID+".json" {
			return nil, fmt.Errorf("channel record filename does not match channelId")
		}
		if _, exists := s.records[record.ChannelID]; exists {
			return nil, fmt.Errorf("duplicate channel record %s", record.ChannelID)
		}
		s.records[record.ChannelID] = stripped(&record)
	}
	return s, nil
}

func decodeStoredRecord(raw []byte, record *Record) error {
	keys := json.NewDecoder(bytes.NewReader(raw))
	opening, err := keys.Token()
	if err != nil || opening != json.Delim('{') {
		return fmt.Errorf("record must be one JSON object")
	}
	seen := make(map[string]struct{})
	for keys.More() {
		token, err := keys.Token()
		if err != nil {
			return err
		}
		name, ok := token.(string)
		if !ok {
			return fmt.Errorf("record field name is not a string")
		}
		if _, duplicate := seen[name]; duplicate {
			return fmt.Errorf("duplicate record field %q", name)
		}
		seen[name] = struct{}{}
		var value json.RawMessage
		if err := keys.Decode(&value); err != nil {
			return err
		}
	}
	if _, err := keys.Token(); err != nil {
		return err
	}
	if _, err := keys.Token(); err != io.EOF {
		return fmt.Errorf("record has trailing JSON")
	}

	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(record); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return fmt.Errorf("record has trailing JSON")
	}
	return nil
}

// Get returns a whole copy of the record: metadata from memory, BEEFs from the
// record's file (CH2-P7). A file that cannot be read leaves the channel
// unavailable until a restart; the metadata copy is still returned, so a
// caller that checks IsUnavailable answers 503 rather than unknown-channel.
func (s *Store) Get(channelID string) (*Record, bool) {
	s.mu.RLock()
	record, ok := s.records[channelID]
	out := cloneRecord(record)
	err := s.loadBEEFs(out)
	s.mu.RUnlock()
	if err != nil {
		s.mu.Lock()
		_ = s.poisonLocked(channelID, poisonWrite, err)
		s.mu.Unlock()
	}
	return out, ok
}

func (s *Store) IsUnavailable(channelID string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, unavailable := s.poisoned[channelID]
	return unavailable
}

// poisonLocked marks channelID durability-uncertain until a restart and tells
// the operator so (CH2-P1): the channel id and the failure only, never a key,
// a signature or the payer.
func (s *Store) poisonLocked(channelID string, kind poisonKind, err error) error {
	if s.poisoned == nil {
		s.poisoned = make(map[string]poisonKind)
	}
	if previous, already := s.poisoned[channelID]; !already || previous != poisonWrite {
		s.poisoned[channelID] = kind
	}
	s.warn("channel record durability is uncertain; the channel refuses changes until the node restarts",
		"channel", channelID, "error", err.Error())
	return coded(CodeUnavailable, err)
}

// warn logs an operator notice. Callers pass channel ids and failure text
// only, never a key, a signature or a payer identity.
func (s *Store) warn(msg string, args ...any) {
	logger := s.logger
	if logger == nil {
		logger = slog.Default()
	}
	logger.Warn(msg, args...)
}

// Snapshot returns metadata copies of every record, without the BEEFs; a
// caller that needs a record's BEEFs asks Get for that channel.
func (s *Store) Snapshot() []*Record {
	s.mu.RLock()
	defer s.mu.RUnlock()
	records := make([]*Record, 0, len(s.records))
	for _, record := range s.records {
		records = append(records, stripped(record))
	}
	return records
}

// admissionSnapshot deliberately copies only admission and expiry metadata.
// Stored BEEFs can be near the configured maximum and must not be cloned by a
// request that only needs counts or expiry candidates.
func (s *Store) admissionSnapshot() []admissionRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	records := make([]admissionRecord, 0, len(s.records))
	for _, record := range s.records {
		records = append(records, admissionOf(record))
	}
	return records
}

// poisonedOrphans counts write-uncertain ids that hold no record: a fresh open
// whose first write failed. They count against max_channels like any record (K3).
func (s *Store) poisonedOrphans() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	count := 0
	for id := range s.poisoned {
		if _, stored := s.records[id]; !stored {
			count++
		}
	}
	return count
}

// admissionEntry is admissionSnapshot for one channel.
func (s *Store) admissionEntry(channelID string) (admissionRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	record, ok := s.records[channelID]
	if !ok {
		return admissionRecord{}, false
	}
	return admissionOf(record), true
}

func admissionOf(record *Record) admissionRecord {
	return admissionRecord{
		ChannelID: record.ChannelID, PayerIdentityKey: record.PayerIdentityKey,
		State: record.State, OpenedAt: record.OpenedAt, RefundLockTime: record.RefundLockTime,
		Confirmed: record.Confirmed, LastSequence: record.LastSequence,
		KeptProof:      record.confirmationOnDisk || len(record.ConfirmationBEEF) != 0,
		CloseDueHeight: record.CloseDueHeight, ReturnMarked: record.ReturnMarked, EarningsInserted: record.EarningsInserted,
		EarningsRefused: record.EarningsRefused, CloseConfirmedHeight: record.CloseConfirmedHeight,
	}
}

// Delete removes a record durably. A record whose last write is uncertain is
// refused (CH2-P1): its file may hold a later state, such as a reissued
// refund, that memory does not, and deleting it would strand the payer.
func (s *Store) Delete(channelID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.records[channelID]; !ok {
		return nil
	}
	if s.poisoned[channelID] == poisonWrite {
		return coded(CodeUnavailable, errors.New("channel durability is uncertain until restart"))
	}
	if err := os.Remove(filepath.Join(s.dir, channelID+".json")); err != nil && !os.IsNotExist(err) {
		return s.poisonLocked(channelID, poisonDelete, fmt.Errorf("delete channel record: %w", err))
	}
	if err := s.syncDirectoryLocked(); err != nil {
		return s.poisonLocked(channelID, poisonDelete, err)
	}
	delete(s.records, channelID)
	delete(s.poisoned, channelID)
	return nil
}

func (s *Store) Insert(record *Record) error {
	if err := validateRecord(record); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, unavailable := s.poisoned[record.ChannelID]; unavailable {
		return coded(CodeUnavailable, errors.New("channel durability is uncertain until restart"))
	}
	if _, exists := s.records[record.ChannelID]; exists {
		return coded(CodeExists, errors.New("channel already exists"))
	}
	copy := cloneRecord(record)
	if err := s.writeLocked(copy); err != nil {
		return s.poisonLocked(record.ChannelID, poisonWrite, err)
	}
	s.records[copy.ChannelID] = stripped(copy)
	return nil
}

func (s *Store) Update(channelID string, change func(*Record) error) (*Record, error) {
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
	if err := s.loadBEEFs(next); err != nil {
		return nil, s.poisonLocked(channelID, poisonWrite, err)
	}
	if err := change(next); err != nil {
		return nil, err
	}
	if err := validateRecord(next); err != nil {
		return nil, err
	}
	if err := s.writeLocked(next); err != nil {
		return nil, s.poisonLocked(channelID, poisonWrite, err)
	}
	s.records[channelID] = stripped(next)
	return next, nil
}

func (s *Store) writeLocked(record *Record) error {
	if s.writeFailure != nil {
		if err := s.writeFailure(); err != nil {
			return fmt.Errorf("write channel record: %w", err)
		}
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("encode channel record: %w", err)
	}
	temp, err := os.CreateTemp(s.dir, ".channel-*.tmp")
	if err != nil {
		return fmt.Errorf("create channel record: %w", err)
	}
	tempName := temp.Name()
	defer os.Remove(tempName)
	if err := temp.Chmod(0o600); err != nil {
		_ = temp.Close()
		return fmt.Errorf("protect channel record: %w", err)
	}
	if _, err := temp.Write(raw); err != nil {
		_ = temp.Close()
		return fmt.Errorf("write channel record: %w", err)
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return fmt.Errorf("sync channel record: %w", err)
	}
	if err := temp.Close(); err != nil {
		return fmt.Errorf("close channel record: %w", err)
	}
	finalName := filepath.Join(s.dir, record.ChannelID+".json")
	if err := os.Rename(tempName, finalName); err != nil {
		return fmt.Errorf("commit channel record: %w", err)
	}
	return s.syncDirectoryLocked()
}

func (s *Store) syncDirectoryLocked() error {
	if s.syncFailure != nil {
		if err := s.syncFailure(); err != nil {
			return fmt.Errorf("sync channel directory: %w", err)
		}
	}
	return syncDirectory(s.dir)
}

func syncDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open channel directory: %w", err)
	}
	err = dir.Sync()
	closeErr := dir.Close()
	if err != nil {
		return fmt.Errorf("sync channel directory: %w", err)
	}
	if closeErr != nil {
		return fmt.Errorf("close channel directory: %w", closeErr)
	}
	return nil
}
