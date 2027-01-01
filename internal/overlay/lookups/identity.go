package lookups

// Canonical upstream primitive — Identity Lookup Service (ls_identity).
//
// Pragmatic transitional placement: hosted in Anvil today; will be
// re-exported from `bsv-blockchain/go-overlay-discovery-services` once
// that repo gains a topic-impl partition for non-SHIP/SLAP canonical
// primitives. Port source:
// `bsv-blockchain/overlay-express-examples/src/services/identity/IdentityLookupServiceFactory.ts`.
//
import (
	"context"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

const (
	identityItemPrefix      = "lk_identity:item:" // lk_identity:item:<txid>:<vout> → JSON identityRecord
	identityKeyIndexPrefix  = "lk_identity:key:"  // lk_identity:key:<identityKey>:<txid>:<vout> → sentinel
	identityCertIndexPrefix = "lk_identity:crt:"  // lk_identity:crt:<certifierKey>:<txid>:<vout> → sentinel
)

// identityRecord is the per-output state kept in LevelDB. AdmittedAt
// (Unix-nanos) drives most-recent-first ordering when multiple certs
// for the same subject exist (e.g. cert rotation).
type identityRecord struct {
	IdentityKey  string `json:"identity_key"`
	CertifierKey string `json:"certifier_key,omitempty"`
	CertType     string `json:"cert_type,omitempty"`
	SerialNumber string `json:"serial_number,omitempty"`
	AdmittedAt   int64  `json:"admitted_at"`
}

// IdentityLookupService implements engine.LookupService for tm_identity.
type IdentityLookupService struct {
	db       *leveldb.DB
	snapshot func() (identitySnapshot, error)
	writer   *identityWriter
	docs     string
	meta     *overlay.MetaData

	evidencePass identityEvidenceLatch
	conversion   identityConversion
	cleanup      identityCleanup
}

// NewIdentityLookupService constructs an Identity lookup on the engine's database.
func NewIdentityLookupService(store *storage.Storage, db *leveldb.DB) (*IdentityLookupService, error) {
	writer, err := newIdentityWriter(store, db)
	if err != nil {
		return nil, err
	}
	service := &IdentityLookupService{
		db: db,
		snapshot: func() (identitySnapshot, error) {
			return db.GetSnapshot()
		},
		writer: writer,
		docs: "Identity Lookup Service (BRC-52): resolve verifiable identity certificates by " +
			"serialNumber, identityKey (subject pubkey hex), certifiers (issuer pubkey hex), or outpoint. " +
			"Subject lookups can filter by certificateTypes and certifiers. Results support offset and limit.",
		meta: &overlay.MetaData{
			Name:        topics.IdentityLookupServiceName,
			Description: "BRC-52 verifiable identity certificate resolution",
			Version:     "1.0.0",
		},
	}
	store.SetIdentityOutputFilter(service.openIdentityOutputFilter)
	return service, nil
}

// ValidateDatabase checks that the service can be registered in this engine.
func (s *IdentityLookupService) ValidateDatabase(store *storage.Storage, db *leveldb.DB) error {
	if s.db != db || store == nil || !store.UsesDatabase(db) {
		return errIdentityWriterDatabase
	}
	return nil
}

// Compile-time assertion that the type satisfies engine.LookupService.
var _ engine.LookupService = (*IdentityLookupService)(nil)

// --- event handlers --------------------------------------------------------

// OutputBlockHeightUpdated is a no-op.
func (s *IdentityLookupService) OutputBlockHeightUpdated(ctx context.Context, txid *chainhash.Hash, blockHeight uint32, blockIndex uint64) error {
	return nil
}

// --- query path ------------------------------------------------------------

// Lookup answers an Identity query.
func (s *IdentityLookupService) Lookup(ctx context.Context, question *lookup.LookupQuestion) (*lookup.LookupAnswer, error) {
	if !lookupguard.GuardedSelection(ctx) {
		return nil, lookupguard.ErrGuardedLookupRequired
	}
	return s.selectIdentity(ctx, question)
}

func (s *IdentityLookupService) selectIdentity(ctx context.Context, question *lookup.LookupQuestion) (*lookup.LookupAnswer, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if question == nil {
		return nil, lookupguard.ErrLookupQuestion
	}
	if question.Service != topics.IdentityLookupServiceName {
		return nil, lookupguard.ErrLookupService
	}
	var members identityQueryMembers
	if err := json.Unmarshal(question.Query, &members); err != nil {
		members = nil
	}
	if members["exactVersion"] != nil {
		return nil, errIdentityBadExact
	}
	if err := s.checkIdentityConversion(); err != nil {
		return nil, err
	}
	q, err := decodeIdentityQuery(members)
	if err != nil {
		return nil, err
	}
	if q.selector == identitySelectNone {
		return formulaList(nil), nil
	}
	return s.lookupIdentityOutputs(ctx, q)
}

// GetDocumentation returns the human-readable description.
func (s *IdentityLookupService) GetDocumentation() string { return s.docs }

// GetMetaData returns the canonical metadata block.
func (s *IdentityLookupService) GetMetaData() *overlay.MetaData { return s.meta }

// --- internal helpers ------------------------------------------------------

// identityHashKey produces <prefix><hash>:<txid>:<vout>.
func identityHashKey(prefix, hashHex string, txid *chainhash.Hash, vout uint32) []byte {
	return []byte(prefix + hashHex + ":" + txid.String() + ":" + strconv.FormatUint(uint64(vout), 10))
}

// decodeIdentityHashKey extracts the trailing outpoint.
func decodeIdentityHashKey(key []byte, prefixLen int) (*transaction.Outpoint, bool) {
	if len(key) < prefixLen {
		return nil, false
	}
	rest := string(key[prefixLen:])
	idx := strings.LastIndexByte(rest, ':')
	if idx != 64 {
		return nil, false
	}
	h, err := chainhash.NewHashFromHex(rest[:64])
	if err != nil {
		return nil, false
	}
	v, err := strconv.ParseUint(rest[idx+1:], 10, 32)
	if err != nil {
		return nil, false
	}
	return &transaction.Outpoint{Txid: *h, Index: uint32(v)}, true
}
