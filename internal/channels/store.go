package channels

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

type Store struct {
	mu           sync.RWMutex
	dir          string
	records      map[string]*Record
	poisoned     map[string]struct{}
	writeFailure func() error
	syncFailure  func() error
}

type admissionRecord struct {
	ChannelID        string
	PayerIdentityKey string
	State            string
	OpenedAt         int64
	RefundLockTime   uint32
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
	s := &Store{dir: dir, records: make(map[string]*Record), poisoned: make(map[string]struct{})}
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
		s.records[record.ChannelID] = &record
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

func (s *Store) Get(channelID string) (*Record, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	record, ok := s.records[channelID]
	return cloneRecord(record), ok
}

func (s *Store) IsUnavailable(channelID string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, unavailable := s.poisoned[channelID]
	return unavailable
}

func (s *Store) poisonLocked(channelID string, err error) error {
	if s.poisoned == nil {
		s.poisoned = make(map[string]struct{})
	}
	s.poisoned[channelID] = struct{}{}
	return coded(CodeUnavailable, err)
}

func (s *Store) Snapshot() []*Record {
	s.mu.RLock()
	defer s.mu.RUnlock()
	records := make([]*Record, 0, len(s.records))
	for _, record := range s.records {
		records = append(records, cloneRecord(record))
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
	}
}

func (s *Store) Delete(channelID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.records[channelID]; !ok {
		return nil
	}
	if err := os.Remove(filepath.Join(s.dir, channelID+".json")); err != nil && !os.IsNotExist(err) {
		return s.poisonLocked(channelID, fmt.Errorf("delete channel record: %w", err))
	}
	if err := s.syncDirectoryLocked(); err != nil {
		return s.poisonLocked(channelID, err)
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
		return s.poisonLocked(record.ChannelID, err)
	}
	s.records[copy.ChannelID] = copy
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
	if err := change(next); err != nil {
		return nil, err
	}
	if err := validateRecord(next); err != nil {
		return nil, err
	}
	if err := s.writeLocked(next); err != nil {
		return nil, s.poisonLocked(channelID, err)
	}
	s.records[channelID] = next
	return cloneRecord(next), nil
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

func validateRecord(r *Record) error {
	if r == nil || len(r.ChannelID) != 64 || r.ChannelID != lowerHex(r.ChannelID) {
		return fmt.Errorf("invalid channelId")
	}
	if _, err := parsePublicKey(r.PayerIdentityKey); err != nil {
		return err
	}
	if _, err := parsePublicKey(r.PayerKey); err != nil {
		return err
	}
	if _, err := parsePublicKey(r.NodeKey); err != nil {
		return err
	}
	if len(r.DepositTxID) != 64 || r.DepositTxID != lowerHex(r.DepositTxID) || r.DepositValue == 0 || r.DepositValue > MaxSatoshis || r.Fee >= r.DepositValue {
		return fmt.Errorf("invalid deposit terms")
	}
	if r.RefundLockTime == 0 || r.RefundLockTime >= 500_000_000 || r.CloseDueHeight >= r.RefundLockTime || r.OpenedAt <= 0 {
		return fmt.Errorf("invalid channel lock")
	}
	if err := validateTransactionSignatureHex(r.RefundSignature); err != nil {
		return fmt.Errorf("invalid refund signature: %w", err)
	}
	refund, err := refundFor(r)
	if err != nil {
		return fmt.Errorf("invalid refund: %w", err)
	}
	digest, err := SignatureHashFor(refund)
	if err != nil {
		return fmt.Errorf("invalid refund digest: %w", err)
	}
	nodeKey, err := parsePublicKey(r.NodeKey)
	if err != nil {
		return err
	}
	refundSignature, err := hex.DecodeString(r.RefundSignature)
	if err != nil || verifyTransactionSignature(refundSignature, digest, nodeKey) != nil {
		return fmt.Errorf("refund signature does not verify")
	}
	switch r.State {
	case StateOpened, StateAwaitingConfirmation, StateActive, StateClosing, StateClosed, StateRefunded:
	default:
		return fmt.Errorf("invalid channel state")
	}
	if r.LastAmount > r.DepositValue-r.Fee || (r.LastSequence == 0) != (r.LastAmount == 0) {
		return fmt.Errorf("invalid update state")
	}
	switch r.State {
	case StateOpened:
		if len(r.DepositBEEF) != 0 || len(r.ConfirmationBEEF) != 0 || r.LastSequence != 0 {
			return fmt.Errorf("opened channel contains funded state")
		}
	case StateAwaitingConfirmation:
		if len(r.DepositBEEF) == 0 || len(r.ConfirmationBEEF) != 0 {
			return fmt.Errorf("awaiting channel has invalid proof state")
		}
	case StateActive, StateClosing, StateClosed:
		if len(r.DepositBEEF) == 0 || len(r.ConfirmationBEEF) == 0 {
			return fmt.Errorf("credited channel lacks its proof")
		}
	}
	if len(r.DepositBEEF) != 0 {
		if err := validatePersistedDeposit(r.DepositBEEF, r); err != nil {
			return err
		}
	}
	if len(r.ConfirmationBEEF) != 0 {
		if err := validatePersistedDeposit(r.ConfirmationBEEF, r); err != nil {
			return err
		}
	}
	if r.LastSequence > 0 {
		if err := validateTransactionSignatureHex(r.LatestSignature); err != nil {
			return fmt.Errorf("invalid latest signature: %w", err)
		}
		latest, _ := hex.DecodeString(r.LatestSignature)
		if err := verifyUpdateSignature(r, r.LastAmount, latest); err != nil {
			return fmt.Errorf("latest signature does not verify: %w", err)
		}
	}
	return nil
}
