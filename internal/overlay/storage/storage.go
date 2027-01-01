// Package storage implements the canonical overlay engine's LevelDB storage.
package storage

import (
	"crypto/rand"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BSVanon/Anvil/internal/errclass"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/syndtr/goleveldb/leveldb"
)

// Storage implements engine.Storage. Multi-key mutations use one LevelDB
// batch; reads spanning several families are not snapshot-consistent.
type Storage struct {
	sidecarEvents        atomic.Pointer[func(topic string, txid fmt.Stringer, outputs []uint32)]
	identityOutputFilter atomic.Pointer[OpenOutputFilter]

	db database

	clock func() time.Time

	insertMu                    sync.Mutex
	sequenceRepairs             atomic.Uint64
	topicSequenceRandom         io.Reader
	completion                  completionCounters
	topicSizeObserverMu         sync.RWMutex
	topicSizeObservers          map[string]func(TopicSize)
	topicSizeTrustMu            sync.RWMutex
	rebuiltTopicSizes           map[string]bool
	provenanceMu                sync.RWMutex
	inboundDefault              provenance.Ingress
	active                      bool
	protectedTopic              map[string]struct{}
	provenanceMigrationSkipped  int
	provenanceActivationSkipped int

	unreadableMu   sync.Mutex
	unreadableBEEF map[chainhash.Hash]struct{}

	// beforeInsertWriteHook is test-only and runs with insertMu held after
	// first-seen checks and before the resulting batch is written.
	beforeInsertWriteHook func()
	// batchAnnotatorHook injects an admission annotation failure before insertMu.
	batchAnnotatorHook func() error
	// beforeAuxWriteHook is test-only and runs after an auxiliary rewrite has
	// read its record and immediately before that rewrite is persisted.
	beforeAuxWriteHook func()

	// provenanceBatchHook is test-only and runs after a durable migration or
	// activation batch. Returning an error simulates a crash between batches.
	provenanceBatchHook func(phase string, processed int) error

	// These node-size backfill seams are test-only. Production uses the bounded
	// default batch size and has no hook.
	nodeSizeBackfillRecordsPerBatch int
	nodeSizeBackfillBatchHook       func(processed int) error
}

// New constructs a Storage around db. InitializeProvenance is deliberately a
// separate boot step because it needs the node's named-peer configuration.
func New(db *leveldb.DB) *Storage { return newStorage(db) }

// NewForBoot leaves completion counts unavailable until engine boot finishes.
func NewForBoot(db database) *Storage { return makeStorage(db) }

// UsesDatabase reports whether db is the exact LevelDB handle used by Storage.
func (s *Storage) UsesDatabase(db *leveldb.DB) bool {
	wrapped, ok := s.db.(completionReadDB)
	if !ok {
		return false
	}
	owned, ok := wrapped.database.(*leveldb.DB)
	return ok && db != nil && owned == db
}

func newStorage(db database) *Storage {
	s := makeStorage(db)
	s.LoadCompletionCounts(true, nil)
	return s
}

func makeStorage(db database) *Storage {
	s := &Storage{
		db:                  completionReadDB{db},
		topicSequenceRandom: rand.Reader,
		topicSizeObservers:  make(map[string]func(TopicSize)),
		rebuiltTopicSizes:   make(map[string]bool),
		inboundDefault:      provenance.IngressPublic,
		protectedTopic:      make(map[string]struct{}),
	}
	// A failed migration leaves the counters unavailable. A later writer retries.
	if err := s.initializeAbandonmentCounts(); err != nil {
		slog.Warn("overlay abandonment count backfill failed", "error_class", errclass.ErrorClass(err))
	}
	return s
}

// SetClock overrides the admission-score clock for tests.
func (s *Storage) SetClock(fn func() time.Time) { s.clock = fn }

func (s *Storage) now() time.Time {
	if s.clock != nil {
		return s.clock()
	}
	return time.Now()
}

var _ engine.Storage = (*Storage)(nil)

func (s *Storage) SetSidecarEvents(record func(topic string, txid fmt.Stringer, outputs []uint32)) {
	s.sidecarEvents.Store(&record)
}
