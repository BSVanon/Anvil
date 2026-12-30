// Package lookup implements the canonical lookup service for a validated
// declared overlay topic.
package lookup

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BSVanon/Anvil/internal/errclass"
	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

const (
	maxQueryBytes  = 16 << 10
	maxCandidates  = 100_000
	maxQueryValues = 256

	// Older completion markers could be set by rebuilds that skipped outputs.
	// Bump this version when capture rules change how stored outputs are indexed.
	completeCoverageVersion byte = 2
)

// Extractor returns the captures belonging to the declaration match that
// admitted vout. The lowest declaration-order rule wins.
type Extractor interface {
	Extract(ctx context.Context, tx *transaction.Transaction, vout uint32) (captures declared.Captures, ok bool, err error)
}

// Options supplies node policy that declarations cannot choose.
type Options struct {
	Namespace     string
	TopicMaxBytes int64
	Now           func() time.Time
	Sidecars      *sidecar.Registry
	Storage       engine.Storage
	AdmissionTime func(context.Context, string, *transaction.Outpoint) (int64, error)
}

// Code is a stable query-refusal category.
type Code string

const (
	CodeInvalidQuery   Code = "invalid_query"
	CodeQueryTooBroad  Code = "query_too_broad"
	CodePagingConflict Code = "paging_conflict"
	PagingConflictText      = "paging members cannot be used with complete lookup"
)

// Error is a fixed-text query refusal. Its message never contains declaration,
// query, or transaction data.
type Error struct {
	Code    Code
	Message string
}

func (e *Error) ErrorClass() string { return string(e.Code) }

func (e *Error) Error() string { return string(e.Code) + ": " + e.Message }

func invalidQuery() error {
	return &Error{Code: CodeInvalidQuery, Message: "query is invalid"}
}

func queryTooBroad() error {
	return &Error{Code: CodeQueryTooBroad, Message: "query exceeds the candidate limit"}
}

var (
	// ErrQuotaExceeded is returned when an admission would cross TopicMaxBytes.
	ErrQuotaExceeded   = &errclass.FixedClass{Class: "lookup_quota", Message: "declared lookup topic quota exceeded"}
	errBadService      = &errclass.FixedClass{Class: "lookup_service", Message: "declared lookup service does not match"}
	errBadEvent        = &errclass.FixedClass{Class: "bad_declared_event", Message: "declared lookup event is invalid"}
	errDamagedRecord   = &errclass.FixedClass{Class: storage.AbandonmentDamagedDeclared, Message: "declared lookup record is damaged"}
	errBadStore        = errors.New("declared lookup storage record is invalid")
	errBadNamespace    = errors.New("declared lookup namespace is invalid")
	errClearIncomplete = &errclass.FixedClass{Class: "lookup_service_failed", Message: "declared lookup clear did not finish"}
)

// LookupService is a canonical engine lookup service backed by LevelDB.
type LookupService struct {
	generation    atomic.Uint64
	declaration   *declared.Declaration
	db            *leveldb.DB
	extractor     Extractor
	namespace     []byte
	primary       []byte
	index         []byte
	usageKey      []byte
	completeKey   []byte
	dirtyKey      []byte
	pending       []byte
	quota         int64
	now           func() time.Time
	sidecars      *sidecar.Registry
	storage       engine.Storage
	admissionTime func(context.Context, string, *transaction.Outpoint) (int64, error)

	mu                  sync.Mutex
	used                int64
	failed              bool
	refusals            atomic.Uint64
	storedBytesRefusals atomic.Uint64

	// testCandidateFetched observes distinct candidates as probes fetch them.
	// It is nil outside tests.
	testCandidateFetched func()
}

type storedRecord struct {
	Outpoint   *string         `json:"outpoint,omitempty"`
	AdmittedAt *int64          `json:"admitted_at,omitempty"`
	Captures   []storedCapture `json:"captures"`
	Indexes    []storedIndex   `json:"indexes"`
}

type storedCapture struct {
	Name    string                  `json:"name"`
	Present bool                    `json:"present"`
	Value   declared.ConvertedValue `json:"value"`
}

type storedIndex struct {
	Name string `json:"name"`
	Key  []byte `json:"key"`
}

type queryValue struct {
	set bool
	raw json.RawMessage
}

type parsedQuery struct {
	values map[string]queryValue
	limit  uint64
	offset uint64
	order  string
}

type resolvedSelector struct {
	selector declared.Selector
	index    *declared.Index
	keys     [][]byte
	outpoint []byte
	foldKey  []byte
	multi    string
}

// QuotaRefusals returns admissions refused by this process for disk quota.
func (s *LookupService) QuotaRefusals() uint64 { return s.refusals.Load() }

// StoredBytesRefusals returns admissions refused because the topic's stored
// outputs and BEEF had reached their separate quota.
func (s *LookupService) StoredBytesRefusals() uint64 { return s.storedBytesRefusals.Load() }

// RecordStoredBytesRefusal records one refusal by the stored-output quota.
func (s *LookupService) RecordStoredBytesRefusal() { s.storedBytesRefusals.Add(1) }

// CheckAdmission enforces the namespace quota before the engine stores an
// output. Writes already admitted by the engine are never refused here.
func (s *LookupService) CheckAdmission() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.quota > 0 && s.used >= s.quota {
		s.refusals.Add(1)
		return ErrQuotaExceeded
	}
	return nil
}

// CompletionMarkerKey returns the node-owned completion marker for a namespace.
func CompletionMarkerKey(namespace string) []byte { return append(append([]byte(namespace), 0), 'c') }

// StoredBytes returns the current quota count: every record's keys and values,
// excluding the persisted usage key.
func (s *LookupService) StoredBytes() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.used
}
