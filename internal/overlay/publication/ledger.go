package publication

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

const (
	FileName       = "publication-delivery.json"
	MaxEntries     = 256
	RetryInterval  = 10 * time.Minute
	WarningAge     = time.Hour
	Expiry         = 7 * 24 * time.Hour
	maxLedgerBytes = 64 << 20
)

// Entry is one advertisement transaction that has not reached every tracker.
// LocalSubmitted is checkpointed as well so a crash between recording and
// local admission resumes safely without minting a replacement transaction.
type Entry struct {
	TxID              string    `json:"txid"`
	Protocol          string    `json:"protocol"`
	Beef              []byte    `json:"beef"`
	RemainingTrackers []string  `json:"remaining_trackers"`
	FirstSeen         time.Time `json:"first_seen"`
	LocalSubmitted    bool      `json:"local_submitted"`
}

type diskState struct {
	Version int     `json:"version"`
	Entries []Entry `json:"entries"`
}

// Ledger durably records per-tracker delivery progress in the node data dir.
type Ledger struct {
	mu      sync.Mutex
	path    string
	entries []Entry
	now     func() time.Time
	logger  *slog.Logger
}

// Open loads the delivery ledger. The clock argument is normally time.Now and
// is injectable so expiry and warning behavior can be tested without waiting.
func Open(dataDir string, logger *slog.Logger, now func() time.Time) (*Ledger, error) {
	if strings.TrimSpace(dataDir) == "" {
		return nil, errors.New("publication delivery ledger: empty data directory")
	}
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if now == nil {
		now = time.Now
	}
	l := &Ledger{path: filepath.Join(dataDir, FileName), logger: logger, now: now}
	if err := l.load(); err != nil {
		return nil, err
	}
	return l, nil
}

func (l *Ledger) load() error {
	f, err := os.Open(l.path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open publication delivery ledger: %w", err)
	}
	defer f.Close()
	limited := io.LimitReader(f, maxLedgerBytes+1)
	body, err := io.ReadAll(limited)
	if err != nil {
		return fmt.Errorf("read publication delivery ledger: %w", err)
	}
	if len(body) > maxLedgerBytes {
		return fmt.Errorf("publication delivery ledger exceeds %d bytes", maxLedgerBytes)
	}
	var state diskState
	if err := json.Unmarshal(body, &state); err != nil {
		return fmt.Errorf("decode publication delivery ledger: %w", err)
	}
	if state.Version != 1 {
		return fmt.Errorf("publication delivery ledger has unsupported version %d", state.Version)
	}
	l.entries = append([]Entry(nil), state.Entries...)
	sort.SliceStable(l.entries, func(i, j int) bool { return l.entries[i].FirstSeen.Before(l.entries[j].FirstSeen) })
	if len(l.entries) > MaxEntries {
		dropped := len(l.entries) - MaxEntries
		l.entries = append([]Entry(nil), l.entries[len(l.entries)-MaxEntries:]...)
		l.logger.Warn("publication delivery ledger exceeded its bound; dropped oldest entries", "count", dropped)
		return l.saveLocked()
	}
	return nil
}

// Add records a transaction before local submission. A repeated txid keeps
// its original first-seen time and progress.
func (l *Ledger) Add(tagged overlay.TaggedBEEF, protocol overlay.Protocol, trackers []string) (string, error) {
	_, _, txid, err := transaction.ParseBeef(tagged.Beef)
	if err != nil || txid == nil {
		return "", fmt.Errorf("publication delivery ledger: parse transaction: %w", err)
	}
	if protocol != overlay.ProtocolSHIP && protocol != overlay.ProtocolSLAP {
		return "", fmt.Errorf("publication delivery ledger: unsupported protocol %q", protocol)
	}
	clean := cleanTrackers(trackers)
	if len(clean) == 0 {
		return "", errors.New("publication delivery ledger: no trackers")
	}
	id := txid.String()
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := range l.entries {
		if l.entries[i].TxID == id {
			return id, nil
		}
	}
	l.entries = append(l.entries, Entry{
		TxID: id, Protocol: string(protocol), Beef: append([]byte(nil), tagged.Beef...),
		RemainingTrackers: clean, FirstSeen: l.now().UTC(),
	})
	if len(l.entries) > MaxEntries {
		dropped := l.entries[0]
		l.entries = append([]Entry(nil), l.entries[1:]...)
		l.logger.Warn("publication delivery ledger is full; dropping oldest entry", "txid", dropped.TxID, "protocol", dropped.Protocol)
	}
	if err := l.saveLocked(); err != nil {
		return "", err
	}
	return id, nil
}

func cleanTrackers(trackers []string) []string {
	seen := make(map[string]struct{}, len(trackers))
	out := make([]string, 0, len(trackers))
	for _, tracker := range trackers {
		tracker = strings.TrimRight(strings.TrimSpace(tracker), "/")
		if tracker == "" {
			continue
		}
		if _, duplicate := seen[tracker]; duplicate {
			continue
		}
		seen[tracker] = struct{}{}
		out = append(out, tracker)
	}
	return out
}

type RetryDecision uint8

const (
	RetryEntry RetryDecision = iota
	PauseEntry
	DropEntry
)

// Retry resumes local admission and then independently retries every tracker.
// Successful progress is persisted immediately; one failure never blocks a
// different entry or tracker. The optional review may pause or discard an
// entry before local admission.
func (l *Ledger) Retry(ctx context.Context, local func(context.Context, Entry) error, remote func(context.Context, Entry, string) error, review ...func(Entry) RetryDecision) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.expireLocked(); err != nil {
		return err
	}
	var retryErrors []error
	for i := 0; i < len(l.entries); {
		entry := &l.entries[i]
		if !entry.LocalSubmitted && len(review) > 0 {
			switch review[0](cloneEntry(*entry)) {
			case PauseEntry:
				i++
				continue
			case DropEntry:
				l.entries = slices.Delete(l.entries, i, i+1)
				if err := l.saveLocked(); err != nil {
					return errors.Join(append(retryErrors, err)...)
				}
				continue
			}
		}
		if !entry.LocalSubmitted {
			if err := local(ctx, cloneEntry(*entry)); err != nil {
				retryErrors = append(retryErrors, fmt.Errorf("submit publication %s locally: %w", entry.TxID, err))
				i++
				continue
			}
			entry.LocalSubmitted = true
			if err := l.saveLocked(); err != nil {
				return errors.Join(append(retryErrors, err)...)
			}
		}
		for trackerIndex := 0; trackerIndex < len(entry.RemainingTrackers); {
			tracker := entry.RemainingTrackers[trackerIndex]
			if err := remote(ctx, cloneEntry(*entry), tracker); err != nil {
				retryErrors = append(retryErrors, fmt.Errorf("deliver publication %s to tracker: %w", entry.TxID, err))
				trackerIndex++
				continue
			}
			entry.RemainingTrackers = append(entry.RemainingTrackers[:trackerIndex], entry.RemainingTrackers[trackerIndex+1:]...)
			if err := l.saveLocked(); err != nil {
				return errors.Join(append(retryErrors, err)...)
			}
		}
		if len(entry.RemainingTrackers) == 0 {
			l.entries = append(l.entries[:i], l.entries[i+1:]...)
			if err := l.saveLocked(); err != nil {
				return errors.Join(append(retryErrors, err)...)
			}
			continue
		}
		i++
	}
	return errors.Join(retryErrors...)
}

func cloneEntry(entry Entry) Entry {
	entry.Beef = append([]byte(nil), entry.Beef...)
	entry.RemainingTrackers = append([]string(nil), entry.RemainingTrackers...)
	return entry
}

// PendingCount returns the number of unexpired transactions still pending.
func (l *Ledger) PendingCount() (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.expireLocked(); err != nil {
		return 0, err
	}
	return len(l.entries), nil
}

// UnsubmittedCount reports entries that are recorded but have not completed
// local admission. A sync pass must not mint replacements for these entries.
func (l *Ledger) UnsubmittedCount(review ...func(Entry) RetryDecision) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.expireLocked(); err != nil {
		return 0, err
	}
	count := 0
	for _, entry := range l.entries {
		if !entry.LocalSubmitted && (len(review) == 0 || review[0](cloneEntry(entry)) == RetryEntry) {
			count++
		}
	}
	return count, nil
}

func (l *Ledger) expireLocked() error {
	cutoff := l.now().UTC().Add(-Expiry)
	kept := l.entries[:0]
	expired := false
	for _, entry := range l.entries {
		if entry.FirstSeen.After(cutoff) {
			kept = append(kept, entry)
			continue
		}
		expired = true
		l.logger.Warn("publication delivery expired after seven days", "txid", entry.TxID, "protocol", entry.Protocol)
	}
	l.entries = kept
	if expired {
		return l.saveLocked()
	}
	return nil
}

func (l *Ledger) saveLocked() error {
	if err := os.MkdirAll(filepath.Dir(l.path), 0o750); err != nil {
		return fmt.Errorf("create publication delivery ledger directory: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(l.path), ".publication-delivery-*")
	if err != nil {
		return fmt.Errorf("create publication delivery ledger temp file: %w", err)
	}
	tmpName := tmp.Name()
	remove := true
	defer func() {
		_ = tmp.Close()
		if remove {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return fmt.Errorf("secure publication delivery ledger: %w", err)
	}
	if err := json.NewEncoder(tmp).Encode(diskState{Version: 1, Entries: l.entries}); err != nil {
		return fmt.Errorf("encode publication delivery ledger: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("sync publication delivery ledger: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close publication delivery ledger: %w", err)
	}
	if err := os.Rename(tmpName, l.path); err != nil {
		return fmt.Errorf("replace publication delivery ledger: %w", err)
	}
	remove = false
	dir, err := os.Open(filepath.Dir(l.path))
	if err != nil {
		return fmt.Errorf("open publication delivery ledger directory: %w", err)
	}
	defer dir.Close()
	if err := dir.Sync(); err != nil {
		return fmt.Errorf("sync publication delivery ledger directory: %w", err)
	}
	return nil
}
