package api

import (
	"bufio"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/errclass"
)

const (
	brc105PrefixFile        = "payment-prefixes-v1.log"
	brc105PrefixHeader      = "anvil-brc105-prefixes-v1\n"
	brc105PrefixTTL         = 15 * time.Minute
	brc105PrefixCapacity    = 8192
	brc105PrefixPerIdentity = 64
	brc105MaxPrefixBytes    = 512
	brc105MaxRecordBytes    = 2048
	brc105CompactAppends    = 1024
	brc105CompactBytes      = 32 << 20
)

var (
	errBRC105PrefixUnknown     = errors.New("payment derivation prefix was not issued by this node")
	errBRC105PrefixExpired     = errors.New("payment derivation prefix has expired")
	errBRC105PrefixUsed        = errors.New("payment derivation prefix was already used")
	errBRC105PrefixIdentity    = errors.New("payment derivation prefix belongs to another identity")
	errBRC105PrefixFull        = errors.New("payment derivation prefix store is full")
	errBRC105PrefixUnavailable = errors.New("payment derivation prefix store is unavailable")
	errBRC105RequiresDataDir   = errclass.Fixed("BRC-105 requires a data directory")
	errBRC105InvalidHeader     = errclass.Fixed("BRC-105 prefix store has an invalid header")

	errBRC105InvalidChecksumFraming = errclass.Fixed("invalid checksum framing")
	errBRC105ChecksumMismatch       = errclass.Fixed("checksum mismatch")
	errBRC105InvalidStoredPrefix    = errclass.Fixed("invalid prefix")
	errBRC105InvalidStoredExpiry    = errclass.Fixed("invalid expiry")
	errBRC105DuplicateStoredIssue   = errclass.Fixed("duplicate issue")
	errBRC105InvalidPriceBinding    = errclass.Fixed("invalid price binding")
	errBRC105InvalidStoredClaim     = errclass.Fixed("invalid claim")
	errBRC105InvalidStoredRelease   = errclass.Fixed("invalid release")
	errBRC105UnknownStoredOperation = errclass.Fixed("unknown operation")
)

type brc105PrefixEntry struct {
	expires  time.Time
	identity string
	used     bool
	txid     string
	bound    brc105PriceBinding // a side-car price bound to the challenge (payment_brc105_bind.go)
}

// Price and Scope appear only on the issue record of a challenge with a price
// binding; every other record is written exactly as before.
type brc105PrefixRecord struct {
	Op       string `json:"op"`
	Prefix   string `json:"prefix"`
	Expires  int64  `json:"expires,omitempty"`
	Identity string `json:"identity,omitempty"`
	TxID     string `json:"txid,omitempty"`
	Price    int64  `json:"price,omitempty"`
	Scope    string `json:"scope,omitempty"`
}

// brc105PrefixStore is Anvil's durable extension to BRC-105. Canon verifies a
// wallet nonce; Anvil additionally records every issued nonce and consumes it
// once before serving the paid request, including across process restarts.
type brc105PrefixStore struct {
	mu          sync.Mutex
	path        string
	file        *os.File
	syncFile    func() error
	syncDir     func(dir string) error // fsync of the data directory (a seam for tests)
	renameFile  func(from, to string) error
	log         *slog.Logger // set by enableBRC105 before the sweep starts; nil logs nothing
	now         func() time.Time
	entries     map[string]brc105PrefixEntry
	recoveries  *brc105RecoveryStore
	pending     map[string]string
	appends     int
	fileBytes   int64
	unavailable bool
	dirty       bool // the journal still holds lines of pruned entries
	stop, done  chan struct{}
}

func openBRC105PrefixStore(dataDir string) (*brc105PrefixStore, error) {
	return openBRC105PrefixStoreWith(dataDir, syncBRC105Directory)
}

// openBRC105PrefixStoreWith opens the store with a given directory-sync
// function, which a new journal's creation and every compaction call.
func openBRC105PrefixStoreWith(dataDir string, syncDir func(string) error, recovery ...*brc105RecoveryStore) (*brc105PrefixStore, error) {
	if strings.TrimSpace(dataDir) == "" {
		return nil, errBRC105RequiresDataDir
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("create BRC-105 data directory: %w", err)
	}
	path := filepath.Join(dataDir, brc105PrefixFile)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open BRC-105 prefix store: %w", err)
	}
	s := &brc105PrefixStore{
		path: path, file: f, now: time.Now,
		entries: make(map[string]brc105PrefixEntry), pending: make(map[string]string),
		syncDir: syncDir, renameFile: os.Rename,
	}
	s.syncFile = func() error { return s.file.Sync() }
	if len(recovery) > 0 {
		s.recoveries = recovery[0]
	}
	if err := s.load(); err != nil {
		_ = f.Close()
		return nil, err
	}
	if err := s.compactStale(); err != nil {
		_ = s.close()
		return nil, err
	}
	return s, nil
}

func (s *brc105PrefixStore) load() error {
	info, err := s.file.Stat()
	if err != nil {
		return fmt.Errorf("stat BRC-105 prefix store: %w", err)
	}
	if info.Size() == 0 {
		if _, err := s.file.WriteString(brc105PrefixHeader); err != nil {
			return fmt.Errorf("initialize BRC-105 prefix store: %w", err)
		}
		if err := s.file.Sync(); err != nil {
			return err
		}
		// The new file's directory entry must reach the disk too, or a power
		// loss after the first issued challenge could lose the whole journal.
		if err := s.syncDir(filepath.Dir(s.path)); err != nil {
			return fmt.Errorf("sync BRC-105 prefix directory: %w", err)
		}
		s.fileBytes = int64(len(brc105PrefixHeader))
		return nil
	}
	s.fileBytes = info.Size()
	if _, err := s.file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	r := bufio.NewReader(s.file)
	header, err := r.ReadString('\n')
	if err != nil || header != brc105PrefixHeader {
		return errBRC105InvalidHeader
	}
	for lineNo := 2; ; lineNo++ {
		line, readErr := r.ReadString('\n')
		if readErr == io.EOF && line == "" {
			break
		}
		if readErr != nil {
			return fmt.Errorf("BRC-105 prefix store record %d is incomplete: %w", lineNo, readErr)
		}
		if len(line) > brc105MaxRecordBytes {
			return fmt.Errorf("BRC-105 prefix store record %d is too large", lineNo)
		}
		var rec brc105PrefixRecord
		if err := decodeBRC105PrefixRecord(strings.TrimSuffix(line, "\n"), &rec); err != nil {
			return fmt.Errorf("BRC-105 prefix store record %d: %w", lineNo, err)
		}
		if err := s.applyLoaded(rec); err != nil {
			return fmt.Errorf("BRC-105 prefix store record %d: %w", lineNo, err)
		}
	}
	_, err = s.file.Seek(0, io.SeekEnd)
	return err
}

func decodeBRC105PrefixRecord(line string, rec *brc105PrefixRecord) error {
	checksum, payload, ok := strings.Cut(line, " ")
	if !ok || len(checksum) != 8 {
		return errBRC105InvalidChecksumFraming
	}
	want, err := hex.DecodeString(checksum)
	if err != nil || len(want) != 4 || hex.EncodeToString(crc32Bytes([]byte(payload))) != checksum {
		return errBRC105ChecksumMismatch
	}
	if err := json.Unmarshal([]byte(payload), rec); err != nil {
		return fmt.Errorf("invalid JSON: %w", err)
	}
	return nil
}

func crc32Bytes(payload []byte) []byte {
	n := crc32.ChecksumIEEE(payload)
	return []byte{byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)}
}

func (s *brc105PrefixStore) applyLoaded(rec brc105PrefixRecord) error {
	if rec.Prefix == "" || len(rec.Prefix) > brc105MaxPrefixBytes {
		return errBRC105InvalidStoredPrefix
	}
	switch rec.Op {
	case "issue":
		if rec.Expires <= 0 {
			return errBRC105InvalidStoredExpiry
		}
		if _, exists := s.entries[rec.Prefix]; exists {
			return errBRC105DuplicateStoredIssue
		}
		bound := brc105PriceBinding{price: rec.Price, scope: rec.Scope}
		if !bound.valid() {
			return errBRC105InvalidPriceBinding
		}
		s.entries[rec.Prefix] = brc105PrefixEntry{expires: time.Unix(0, rec.Expires), identity: rec.Identity, bound: bound}
	case "claim", "use":
		entry, exists := s.entries[rec.Prefix]
		if !exists || entry.used || rec.TxID == "" {
			return errBRC105InvalidStoredClaim
		}
		entry.used, entry.txid = true, rec.TxID
		s.entries[rec.Prefix] = entry
	case "release":
		entry, exists := s.entries[rec.Prefix]
		if !exists || !entry.used || rec.TxID == "" || entry.txid != rec.TxID {
			return errBRC105InvalidStoredRelease
		}
		entry.used, entry.txid = false, ""
		s.entries[rec.Prefix] = entry
	default:
		return errBRC105UnknownStoredOperation
	}
	return nil
}

func (s *brc105PrefixStore) issue(prefix, identity string) error {
	return s.issueBound(prefix, identity, brc105PriceBinding{})
}

// issueBound issues prefix with bound written in the same issue record.
func (s *brc105PrefixStore) issueBound(prefix, identity string, bound brc105PriceBinding) error {
	if prefix == "" || len(prefix) > brc105MaxPrefixBytes || identity == "" || !bound.valid() {
		return errors.New("invalid BRC-105 prefix")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.prepareWriteLocked(); err != nil {
		return err
	}
	now := s.now()
	retained := s.pruneExpired(now)
	if _, exists := s.entries[prefix]; exists {
		return errors.New("duplicate BRC-105 prefix")
	}
	if s.outstandingLocked(identity) >= brc105PrefixPerIdentity {
		return errBRC105PrefixFull
	}
	if len(s.entries)-retained >= brc105PrefixCapacity {
		if err := s.compactLocked(now); err != nil {
			return err
		}
		if len(s.entries) >= brc105PrefixCapacity {
			return errBRC105PrefixFull
		}
	}
	expires := now.Add(brc105PrefixTTL)
	if err := s.appendLocked(brc105PrefixRecord{Op: "issue", Prefix: prefix, Expires: expires.UnixNano(), Identity: identity,
		Price: bound.price, Scope: bound.scope}); err != nil {
		return err
	}
	s.entries[prefix] = brc105PrefixEntry{expires: expires, identity: identity, bound: bound}
	return nil
}

func (s *brc105PrefixStore) outstandingLocked(identity string) int {
	count := 0
	for _, entry := range s.entries {
		if entry.identity == identity && !entry.used {
			count++
		}
	}
	return count
}

// check reports whether claim would accept prefix for identity now, so no
// payment is kept on disk for a prefix claim would refuse. Like claim, it
// first writes a release left pending; it writes nothing else.
func (s *brc105PrefixStore) check(prefix, identity string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.prepareWriteLocked(); err != nil {
		return err
	}
	_, err := s.claimableLocked(prefix, identity)
	return err
}

// claimedBy reports whether prefix is held by txid for identity: the claim an
// earlier attempt of the same payment left in place because its insertion did
// not complete. Such a retry keeps that claim instead of making one.
func (s *brc105PrefixStore) claimedBy(prefix, identity, txid string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.claimedByLocked(prefix, identity, txid)
}

func (s *brc105PrefixStore) claimedByLocked(prefix, identity, txid string) bool {
	entry, ok := s.entries[prefix]
	return ok && entry.used && txid != "" && entry.txid == txid && identity != "" && entry.identity == identity
}

func (s *brc105PrefixStore) claimableLocked(prefix, identity string) (brc105PrefixEntry, error) {
	entry, ok := s.entries[prefix]
	switch {
	case !ok:
		return entry, errBRC105PrefixUnknown
	case !s.now().Before(entry.expires):
		return entry, errBRC105PrefixExpired
	case entry.used:
		return entry, errBRC105PrefixUsed
	case entry.identity == "" || entry.identity != identity:
		return entry, errBRC105PrefixIdentity
	}
	return entry, nil
}

func (s *brc105PrefixStore) claim(prefix, identity, txid string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.prepareWriteLocked(); err != nil {
		return err
	}
	entry, err := s.claimableLocked(prefix, identity)
	if err != nil {
		return err
	}
	if txid == "" {
		return errors.New("invalid BRC-105 transaction ID")
	}
	if err := s.appendLocked(brc105PrefixRecord{Op: "claim", Prefix: prefix, TxID: txid}); err != nil {
		return fmt.Errorf("%w: claim", errBRC105PrefixUnavailable)
	}
	entry.used, entry.txid = true, txid
	s.entries[prefix] = entry
	return nil
}

func (s *brc105PrefixStore) release(prefix, txid string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.prepareWriteLocked(); err != nil {
		return err
	}
	entry, ok := s.entries[prefix]
	if !ok {
		return errBRC105PrefixUnknown
	}
	if !entry.used || entry.txid != txid {
		return errBRC105PrefixUsed
	}
	if err := s.appendLocked(brc105PrefixRecord{Op: "release", Prefix: prefix, TxID: txid}); err != nil {
		s.pending[prefix] = txid
		return fmt.Errorf("%w: release", errBRC105PrefixUnavailable)
	}
	entry.used, entry.txid = false, ""
	s.entries[prefix] = entry
	return nil
}
