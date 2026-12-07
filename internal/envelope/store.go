package envelope

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BSVanon/Anvil/internal/store"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

var (
	prefixDurable = []byte("d:") // d:<topic>:<key> → envelope JSON
)

// Store manages both ephemeral and durable data envelopes.
// Durable envelopes are persisted to LevelDB. Ephemeral envelopes
// are held in memory with TTL-based expiration.
type Store struct {
	db                      *leveldb.DB
	ephemeral               map[string]*Envelope // key → envelope
	ephemeralOrigins        map[string]Origin
	ephemeralByTopic        map[string][]*Envelope
	ephemeralPublicByTopic  map[string][]*Envelope
	ephemeralPublicByPrefix map[string][]*Envelope
	ephemeralGossipPublic   map[string][]*Envelope
	ephemeralNoHeartbeat    map[string][]*Envelope
	ephemeralPublicNoHB     map[string][]*Envelope
	mu                      sync.RWMutex

	publicMu            sync.RWMutex
	publicDurableCounts map[string]int
	publicDurableLatest map[string]int64
	durableTopicCounts  map[string]int
	gossipDurableCounts map[string]int

	maxEphemeralTTL  int         // max TTL seconds for ephemeral envelopes
	maxDurableSize   int         // max payload size in bytes for durable envelopes
	maxDurableStoreB int64       // max total durable store size in bytes (0 = unlimited)
	durableFull      atomic.Bool // set by CheckDurableCapacity, checked on write
	durableMu        sync.Mutex  // serializes LevelDB writes with cached durable counts
	// pinMu guards rule pins and pinCount (rulepin.go). Order: durableMu or
	// mu, then pinMu, then publicMu.
	pinMu         sync.Mutex
	pinCount      expiringPinCount
	maxFutureSkew atomic.Int64 // seconds a timestamp may lead the receive time
}

// NewStore opens or creates an envelope store.
func NewStore(path string, maxEphemeralTTL, maxDurableSize int, migrationStarted ...func(string) error) (*Store, error) {
	db, err := store.OpenWithRecover(path, nil)
	if err != nil {
		return nil, fmt.Errorf("open envelope store: %w", err)
	}
	s := &Store{
		db:                      db,
		ephemeral:               make(map[string]*Envelope),
		ephemeralOrigins:        make(map[string]Origin),
		ephemeralByTopic:        make(map[string][]*Envelope),
		ephemeralPublicByTopic:  make(map[string][]*Envelope),
		ephemeralPublicByPrefix: make(map[string][]*Envelope),
		ephemeralGossipPublic:   make(map[string][]*Envelope),
		ephemeralNoHeartbeat:    make(map[string][]*Envelope),
		ephemeralPublicNoHB:     make(map[string][]*Envelope),
		publicDurableCounts:     make(map[string]int),
		publicDurableLatest:     make(map[string]int64),
		durableTopicCounts:      make(map[string]int),
		gossipDurableCounts:     make(map[string]int),
		maxEphemeralTTL:         maxEphemeralTTL,
		maxDurableSize:          maxDurableSize,
	}
	s.maxFutureSkew.Store(int64(DefaultMaxFutureSkew / time.Second))
	var started func(string) error
	if len(migrationStarted) > 0 {
		started = migrationStarted[0]
	}
	if err := s.initializeDurableIndexes(started); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("initialize envelope indexes: %w", err)
	}
	if err := s.initializeDurableOrigins(started, nil); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("initialize envelope origins: %w", err)
	}
	return s, nil
}

// SetMaxDurableStoreMB sets the maximum durable store size in megabytes.
// When exceeded, new durable writes are rejected. Call CheckDurableCapacity
// periodically to update the full flag.
func (s *Store) SetMaxDurableStoreMB(mb int) {
	if mb > 0 {
		s.maxDurableStoreB = int64(mb) * 1024 * 1024
	}
}

// CheckDurableCapacity estimates durable store size and sets the full flag.
// Call periodically (e.g., every 30 seconds alongside ephemeral sweep).
// Returns (sizeBytes, isFull).
func (s *Store) CheckDurableCapacity() (int64, bool) {
	if s.maxDurableStoreB <= 0 {
		return 0, false
	}
	var size int64
	iter := s.db.NewIterator(util.BytesPrefix(prefixDurable), nil)
	for iter.Next() {
		size += int64(len(iter.Key()) + len(iter.Value()))
	}
	iter.Release()
	size += s.rulePinBytes()
	full := size >= s.maxDurableStoreB
	s.durableFull.Store(full)
	return size, full
}

// Close closes the underlying LevelDB.
func (s *Store) Close() error {
	return s.db.Close()
}

// Ingest validates and stores an envelope. Rejects unsigned or invalid envelopes.
func (s *Store) Ingest(env *Envelope) error {
	return s.IngestFrom(env, LocalOrigin())
}

// IngestFrom stores an envelope with a local-only snapshot of its first
// accepted ingress. Exact duplicates retain the origin already stored.
func (s *Store) IngestFrom(env *Envelope, origin Origin) error {
	if err := env.Validate(); err != nil {
		return fmt.Errorf("invalid envelope: %w", err)
	}
	if err := s.admitTimestamp(env); err != nil {
		return err
	}

	if env.Durable {
		return s.storeDurable(env, origin)
	}
	return s.storeEphemeral(env, origin)
}

func (s *Store) storeDurable(env *Envelope, origin Origin) error {
	if s.durableFull.Load() {
		return fmt.Errorf("durable store full: max capacity reached, rejecting new writes")
	}
	if len(env.Payload) > s.maxDurableSize {
		return fmt.Errorf("payload %d bytes exceeds max %d", len(env.Payload), s.maxDurableSize)
	}

	data, err := env.Marshal()
	if err != nil {
		return fmt.Errorf("marshal envelope: %w", err)
	}

	return s.writeDurable(env, data, origin)
}

func (s *Store) storeEphemeral(env *Envelope, origin Origin) error {
	if env.TTL > s.maxEphemeralTTL {
		return fmt.Errorf("TTL %d exceeds max %d", env.TTL, s.maxEphemeralTTL)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.pinEphemeralLocked(env); err != nil {
		return err // not stored, so not published
	}
	s.putEphemeralLocked(env, origin)
	return nil
}

// Delete removes an envelope by topic and key from both durable and ephemeral
// storage. Returns whether anything was deleted.
func (s *Store) Delete(topic, key string) (bool, error) {
	if topic == "" || key == "" {
		return false, fmt.Errorf("topic and key required")
	}

	deleted := false
	durableKey := durablePrimaryKey(topic, key)
	if ok, err := s.db.Has(durableKey, nil); err != nil {
		return false, fmt.Errorf("check durable envelope: %w", err)
	} else if ok {
		data, getErr := s.db.Get(durableKey, nil)
		if getErr != nil {
			return false, fmt.Errorf("read durable envelope: %w", getErr)
		}
		env, _ := UnmarshalEnvelope(data)
		if err := s.deleteDurable(durableKey, env); err != nil {
			return false, fmt.Errorf("delete durable envelope: %w", err)
		}
		deleted = true
	}

	s.mu.Lock()
	if env, ok := s.ephemeral[key]; ok {
		s.removeEphemeralLocked(key, env)
		deleted = true
	}
	s.mu.Unlock()

	return deleted, nil
}

// DeduplicateDurable removes older durable envelopes that share the same
// topic and publisher pubkey as the given envelope, keeping only the newest.
// Used for topics like anvil:catalog where one entry per publisher should win.
// Equal timestamps keep the entry with the lexicographically lower stable
// envelope order ID; an identical ID keeps the value already stored.
// Returns the number of entries removed.
func (s *Store) DeduplicateDurable(env *Envelope) int {
	s.durableMu.Lock()
	defer s.durableMu.Unlock()

	prefix := append(append([]byte{}, prefixDurable...), []byte(env.Topic+":")...)

	type candidate struct {
		key []byte
		env *Envelope
	}
	var candidates []candidate
	winner := -1
	iter := s.db.NewIterator(util.BytesPrefix(prefix), nil)
	for iter.Next() {
		stored, err := UnmarshalEnvelope(iter.Value())
		if err != nil {
			continue
		}
		if !strings.EqualFold(stored.Pubkey, env.Pubkey) {
			continue
		}
		key := append([]byte(nil), iter.Key()...)
		candidates = append(candidates, candidate{key: key, env: stored})
		index := len(candidates) - 1
		if winner < 0 || envelopeBefore(stored, candidates[winner].env) {
			winner = index
		}
	}
	iter.Release()

	deleted := 0
	for index, candidate := range candidates {
		if index == winner {
			continue
		}
		if err := s.deleteDurableLocked(candidate.key, candidate.env); err == nil {
			deleted++
		}
	}
	return deleted
}

// StoreEphemeralDirect stores an envelope unvalidated, pinning as ingest does. Tests only.
func (s *Store) StoreEphemeralDirect(env *Envelope) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.pinEphemeralLocked(env)
	s.putEphemeralLocked(env, LocalOrigin())
}

// QueryByTopic returns envelopes matching the given topic.
// Searches both durable (LevelDB) and ephemeral (memory) stores.
// Results are sorted newest-first (by timestamp descending) and
// limited after merging both stores, so limit=1 always returns the
// most recent envelope regardless of storage type.
func (s *Store) QueryByTopic(topic string, limit int) ([]*Envelope, error) {
	var results []*Envelope

	// Query durable store (collect all, sort later)
	prefix := append(append([]byte{}, prefixDurable...), []byte(topic+":")...)
	iter := s.db.NewIterator(util.BytesPrefix(prefix), nil)
	defer iter.Release()

	for iter.Next() {
		env, err := UnmarshalEnvelope(iter.Value())
		if err != nil {
			continue
		}
		results = append(results, env)
	}
	if err := iter.Error(); err != nil {
		return nil, fmt.Errorf("iterate durable: %w", err)
	}

	// Query ephemeral store
	s.mu.RLock()
	for _, env := range s.ephemeral {
		if env.Topic == topic && !env.IsExpired() {
			results = append(results, env)
		}
	}
	s.mu.RUnlock()

	// Sort newest-first by timestamp
	sort.Slice(results, func(i, j int) bool {
		return results[i].Timestamp > results[j].Timestamp
	})

	// Apply limit after merge + sort
	if limit > 0 && len(results) > limit {
		results = results[:limit]
	}

	return results, nil
}

// ExpireEphemeral removes expired ephemeral envelopes and expired rule pins.
// Call periodically.
func (s *Store) ExpireEphemeral() int {
	expired := s.expireEphemeralEnvelopes()
	s.pruneExpiredPins()
	return expired
}

func (s *Store) expireEphemeralEnvelopes() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	expired := 0
	for key, env := range s.ephemeral {
		if env.IsExpired() {
			s.removeEphemeralLocked(key, env)
			expired++
		}
	}
	return expired
}

// CountEphemeral returns the number of ephemeral envelopes in memory.
func (s *Store) CountEphemeral() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.ephemeral)
}

// CountDurable returns the number of durable envelopes.
func (s *Store) CountDurable() int {
	count := 0
	iter := s.db.NewIterator(util.BytesPrefix(prefixDurable), nil)
	defer iter.Release()
	for iter.Next() {
		count++
	}
	return count
}

// LatestByTopic returns the most recent envelope timestamp (unix) per topic.
func (s *Store) LatestByTopic() map[string]int64 {
	latest := make(map[string]int64)

	iter := s.db.NewIterator(util.BytesPrefix(prefixDurable), nil)
	for iter.Next() {
		env, err := UnmarshalEnvelope(iter.Value())
		if err != nil {
			continue
		}
		if env.Timestamp > latest[env.Topic] {
			latest[env.Topic] = env.Timestamp
		}
	}
	iter.Release()

	s.mu.RLock()
	for _, env := range s.ephemeral {
		if !env.IsExpired() && env.Timestamp > latest[env.Topic] {
			latest[env.Topic] = env.Timestamp
		}
	}
	s.mu.RUnlock()

	return latest
}

// Topics returns a map of topic → envelope count across both ephemeral and durable stores.
func (s *Store) Topics() map[string]int {
	topics := make(map[string]int)

	// Count durable envelopes from LevelDB
	iter := s.db.NewIterator(util.BytesPrefix(prefixDurable), nil)
	for iter.Next() {
		env, err := UnmarshalEnvelope(iter.Value())
		if err != nil {
			continue
		}
		topics[env.Topic]++
	}
	iter.Release()

	// Count ephemeral envelopes
	s.mu.RLock()
	for _, env := range s.ephemeral {
		if !env.IsExpired() {
			topics[env.Topic]++
		}
	}
	s.mu.RUnlock()

	return topics
}
