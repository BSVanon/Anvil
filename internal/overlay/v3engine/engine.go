// Package v3engine wires Anvil's canonical-engine pieces (storage adapter,
// topic adapters, lookup services, chain tracker) into a single
// engine.Engine instance ready for HTTP route handlers. This integration layer
// owns no business logic, only the construction
// glue + the canonical-route HTTP handlers (handlers.go).
//
// The package name distinguishes it from the legacy bridge code in
// internal/overlay/canonical/.
package v3engine

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/declared"
	declaredadmission "github.com/BSVanon/Anvil/internal/overlay/declared/admission"
	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/BSVanon/Anvil/internal/overlay/lookups"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/ship"
	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/slap"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	sdklookup "github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

// countingLookup decorates every state-changing LookupService callback. The
// interface is implemented explicitly so an upstream callback cannot be
// silently promoted past the consistency wrapper.
type countingLookup struct {
	inner        engine.LookupService
	reg          *health.Registry
	index        *builtinIndexState
	completion   *owedCompletion
	builtinTopic string
	// spent, when set, is told of each spent output (spent_event.go).
	spent spentEvent
}

var _ engine.LookupService = countingLookup{}

type dirtyLookup interface{ MarkDirty() error }
type declaredLookup interface{ DeclaredManager() string }

func (c countingLookup) markDirty(topic string) error {
	marker, ok := c.inner.(dirtyLookup)
	if !ok {
		if topic == "" {
			topic = c.builtinTopic
		}
		return c.index.mark(topic, c.reg)
	}
	if topic == "" {
		if declared, ok := c.inner.(declaredLookup); ok {
			topic = declared.DeclaredManager()
		}
	}
	c.reg.SuggestDeclaredReindex(topic)
	return marker.MarkDirty()
}

func (c countingLookup) failureTopic() string {
	if declared, ok := c.inner.(declaredLookup); ok {
		return declared.DeclaredManager()
	}
	if metadata := c.inner.GetMetaData(); metadata != nil {
		return metadata.Name
	}
	return "lookup"
}

func (c countingLookup) OutputAdmittedByTopic(ctx context.Context, payload *engine.OutputAdmittedByTopic) error {
	topic := ""
	if payload != nil {
		topic = payload.Topic
	}
	return c.stateChange(ctx, topic, func() bool { return c.retriesAdmission(ctx, payload) }, func() error {
		return c.inner.OutputAdmittedByTopic(ctx, payload)
	})
}

func (c countingLookup) OutputSpent(ctx context.Context, payload *engine.OutputSpent) error {
	topic := ""
	if payload != nil {
		topic = payload.Topic
	}
	c.noteSpent(ctx, payload)
	retried := func() bool {
		return payload != nil && c.retriesRemoval(ctx, topic, payload.Outpoint)
	}
	return c.stateChange(ctx, topic, retried, func() error { return c.inner.OutputSpent(ctx, payload) })
}

func (c countingLookup) OutputNoLongerRetainedInHistory(ctx context.Context, outpoint *transaction.Outpoint, topic string) error {
	retried := func() bool { return c.retriesRemoval(ctx, topic, outpoint) }
	return c.stateChange(ctx, topic, retried, func() error {
		return c.inner.OutputNoLongerRetainedInHistory(ctx, outpoint, topic)
	})
}

func (c countingLookup) OutputEvicted(ctx context.Context, outpoint *transaction.Outpoint) error {
	return c.stateChange(ctx, "", nil, func() error { return c.inner.OutputEvicted(ctx, outpoint) })
}

func (c countingLookup) OutputBlockHeightUpdated(ctx context.Context, txid *chainhash.Hash, height uint32, index uint64) error {
	return c.inner.OutputBlockHeightUpdated(ctx, txid, height, index)
}

func (c countingLookup) Lookup(ctx context.Context, question *sdklookup.LookupQuestion) (*sdklookup.LookupAnswer, error) {
	return c.inner.Lookup(ctx, question)
}

func (c countingLookup) GetDocumentation() string       { return c.inner.GetDocumentation() }
func (c countingLookup) GetMetaData() *overlay.MetaData { return c.inner.GetMetaData() }

// Config holds the construction inputs for the canonical Anvil engine.
//
// Storage is required: the engine's Submit/Lookup pipeline calls into
// every method of engine.Storage and panics on nil access.
//
// HeadersStore is required because the engine validates BEEF merkle
// proofs via go-sdk's SPV verifier, which needs a ChainTracker. Anvil's
// existing *headers.Store satisfies the chaintracker.ChainTracker
// contract directly (see internal/headers/store.go IsValidRootForHeight
// + CurrentHeight), so no adapter is needed.
//
// LookupDB is the LevelDB handle the lookup services use for their own
// per-service indexes (built-in prefixes such as lk_uhrp:, and the declared
// topics' fingerprint namespaces).
// Identity requires the storage adapter's underlying database handle.
// Engine construction refuses a separate lookup handle when identity is enabled.
//
// HostingURL is the public URL where Anvil serves canonical routes;
// surfaces in the engine's SHIP/SLAP advertisement responses. Empty
// string is allowed for offline/test setups.
//
// Federation fields are optional. Leaving them nil keeps single-node behavior:
// no SHIP/SLAP advertising, no GASP sync,
// no peer discovery. Operators that want canonical BRC-88 federation
// populate them; cmd/anvil/main.go wires them when
// cfg.Overlay.EnableGASPSync is true.
//
// Nil-safety scope: the upstream Engine guards on *nil Advertiser*
// (SyncAdvertisements returns early at engine.go:894) and on empty
// SyncConfiguration (StartGASPSync iterates an empty map). It does NOT
// tolerate a non-nil Advertiser whose FindAllAdvertisements returns an
// error — SyncAdvertisements propagates that error and aborts.
// Therefore the federation.Advertiser ErrUnimplemented stub MUST stay
// unwired (Advertiser field nil) until it implements all four methods;
// setting it before then would break advertisement sync.
type Config struct {
	Storage      *anvilstorage.Storage
	HeadersStore *headers.Store
	LookupDB     *leveldb.DB
	// LookupIndexMarkerDir is the fallback directory if the output database cannot write a marker.
	LookupIndexMarkerDir string
	HostingURL           string

	// DeclaredDir holds app-provided declaration files. It is optional for
	// library callers; the daemon supplies <data_dir>/topics.
	DeclaredDir   string
	BuiltinTopics []string
	// UHRPLegacyRefuse makes a current submission refuse a legacy OP_RETURN
	// UHRP advert for tm_uhrp (overlay.uhrp_legacy_admit = false). The zero
	// value admits, like the key's default; historical submissions are never
	// refused.
	UHRPLegacyRefuse      bool
	TopicMaxBytes         int64
	TopicQuotaWarnPercent int
	NetworkCheck          declaredadmission.NetworkCheck
	SeedRefused           []declared.Refused
	Sidecars              *sidecar.Registry
	OnDeclaredLoad        func([]declared.Loaded, []declared.Refused, map[string]*declaredlookup.LookupService, map[string]bool)

	// Logger receives structured admission diagnostics from the canonical
	// topic managers (per-output skip reasons at Debug, no-op admits at
	// Warn) — the observability the canonical TypeScript managers emit
	// via console.debug/console.warn that Anvil's ports previously
	// dropped. Nil falls back to slog.Default(); it never changes the
	// HTTP contract, only what is logged.
	Logger *slog.Logger

	// Advertiser publishes/revokes/parses SHIP+SLAP advertisements on
	// behalf of this node. Nil disables auto-advertising. See
	// internal/overlay/federation/ for Anvil's implementation, built on
	// go-sdk's canonical admin-token PushDrop template.
	Advertiser advertiser.Advertiser
	// SyncConfiguration is the per-topic GASP policy map. Empty/nil
	// disables GASP sync. Typical setup: every active topic gets
	// {Type: SyncConfigurationSHIP} so peers are discovered via SLAP
	// lookup at sync time.
	SyncConfiguration map[string]engine.SyncConfiguration
	// SHIPTrackers / SLAPTrackers are bootstrap URLs the lookup
	// resolver queries when discovering peers via SHIP/SLAP. Empty
	// disables external discovery (engine still serves inbound GASP
	// requests).
	SHIPTrackers []string
	SLAPTrackers []string
	// LookupResolver queries external overlay nodes for SHIP/SLAP
	// advertisements; required if SyncConfiguration uses SHIP-type
	// discovery. Anvil supplies a go-sdk-backed canonical resolver.
	LookupResolver engine.LookupResolverProvider
	// Broadcaster propagates submitted transactions to the wider
	// network (ARC etc.). Required if the engine is expected to publish
	// SHIP/SLAP advertisements on-chain or relay admitted transactions.
	// Anvil's existing internal/broadcaster satisfies this interface.
	Broadcaster transaction.Broadcaster
	// SHIPStorage / SLAPStorage are optional pre-constructed local
	// adapters for the canonical SHIP/SLAP topic managers + lookup
	// services. Production wiring in cmd/anvil/main.go constructs these
	// once and shares them between v3engine.New (for tm_ship/tm_slap
	// admission + ls_ship/ls_slap queries) and federation.NewAdvertiser
	// (for outbound CreateAdvertisements/FindAllAdvertisements/Revoke).
	// Nil triggers a default construction from LookupDB inside
	// v3engine.New — useful for tests and callers that don't operate
	// the federation Advertiser separately.
	SHIPStorage *federation.SHIPStorage
	SLAPStorage *federation.SLAPStorage
	// IdentityLookup optionally supplies the daemon's reconciled identity service.
	IdentityLookup *lookups.IdentityLookupService

	// storageOverride, when non-nil, stands in for Storage beneath the
	// engine's detached view of storage (see detached.go). Tests set it to put
	// a fault-injecting store between that view and the real one.
	storageOverride  engine.Storage
	declaredBEEFCaps map[string]uint64
	// spentOverride stands in for the side-car journal as the spent-output
	// reporter, so a test sees the events the engine would send.
	spentOverride spentEvent

	// BeforeCompletionBoot is a test seam after registration and before
	// the boot sweep. The daemon leaves it nil.
	BeforeCompletionBoot func(*engine.Engine)
}

// New constructs an engine.Engine wired with Anvil's four canonical
// topic adapters and four canonical lookup services. Returns an error
// rather than panicking on missing required Config fields so callers
// (cmd/anvil/main.go, integration tests) can fail loudly at boot.
//
// Federation surfaces (Advertiser, SyncConfiguration, SHIPTrackers,
// SLAPTrackers, LookupResolver, Broadcaster) are passed through
// transparently. Leaving them nil produces a single-node engine — no
// SHIP/SLAP advertising, no GASP peer discovery, no transaction
// propagation. The upstream Engine guards every federation pathway on
// nil. Populating them enables canonical BRC-88 federation, including
// advertising, peer discovery, transaction propagation, and SHIP/SLAP lookup.
//
// BroadcastFacilitator remains unset; Anvil doesn't currently use the
// canonical topic-broadcaster facilitator pattern.
func New(cfg *Config) (*engine.Engine, error) {
	if cfg == nil {
		return nil, errors.New("v3engine: nil config")
	}
	if cfg.Storage == nil {
		return nil, errors.New("v3engine: nil storage")
	}
	if cfg.HeadersStore == nil {
		return nil, errors.New("v3engine: nil headers store")
	}
	if cfg.LookupDB == nil {
		return nil, errors.New("v3engine: nil lookup db")
	}

	cfg.Storage.BeginCompletionBoot()

	// Resolve the admission-diagnostics logger once. Nil is valid (tests,
	// minimal callers) — fall back to slog.Default() so production always
	// narrates skips/no-op admits. Debug-level per-output skips stay
	// suppressed unless the operator lowers the level; Warn no-op admits
	// show by default.
	lg := cfg.Logger
	if lg == nil {
		lg = slog.Default()
	}

	managers := make(map[string]engine.TopicManager)
	lookupServices := make(map[string]engine.LookupService)
	cfg.declaredBEEFCaps = make(map[string]uint64)
	if err := addConfiguredTopics(cfg, lg, managers, lookupServices); err != nil {
		return nil, err
	}

	// Canonical BRC-88 SHIP/SLAP topic managers + lookup services from
	// bsv-blockchain/go-overlay-discovery-services. Storage is Anvil's
	// LevelDB-backed adapter from internal/overlay/federation. The
	// canonical TopicManagers index inbound advertisements; the
	// LookupServices answer ls_ship / ls_slap queries. Both are always
	// registered — federation participation is gated downstream by
	// the Advertiser + LookupResolver wiring in Config.
	//
	// SHIPStorage + SLAPStorage may be supplied by the caller (typical
	// production wiring in cmd/anvil/main.go, where the federation
	// Advertiser also references them) or constructed here from
	// cfg.LookupDB (test wiring + backwards compat for callers that
	// just want the engine without separate federation plumbing).
	shipStore := cfg.SHIPStorage
	if shipStore == nil {
		shipStore = federation.NewSHIPStorage(cfg.LookupDB)
	}
	slapStore := cfg.SLAPStorage
	if slapStore == nil {
		slapStore = federation.NewSLAPStorage(cfg.LookupDB)
	}
	shipLookup := ship.NewLookupService(shipStore)
	slapLookup := slap.NewLookupService(slapStore)
	managers[ship.Topic] = ship.NewTopicManager(shipStore, shipLookup)
	managers[slap.Topic] = slap.NewTopicManager(slapStore, slapLookup)
	// The library answers ls_ship / ls_slap with freeform outpoints, which an
	// SDK client cannot read; the wrapper answers as the canonical services do,
	// with formulas the engine hydrates into an output-list.
	lookupServices[ship.Service] = federation.NewSHIPFormulaLookup(shipLookup, shipStore)
	lookupServices[slap.Service] = federation.NewSLAPFormulaLookup(slapLookup, slapStore)

	var store engine.Storage = cfg.Storage
	if cfg.storageOverride != nil {
		store = cfg.storageOverride
	}
	declaredServices := make(map[string]*declaredlookup.LookupService)
	for _, service := range lookupServices {
		if declaredService, ok := service.(*declaredlookup.LookupService); ok {
			declaredServices[declaredService.DeclaredManager()] = declaredService
		}
	}
	coord := newIntentCoordinator(cfg.Storage, declaredServices)
	completion := newOwedCompletion(cfg.Storage, coord, lg)
	completion.lookupDB, completion.declarationsDir = cfg.LookupDB, cfg.DeclaredDir
	for name, manager := range managers {
		if service := declaredServices[name]; service != nil {
			if setter, ok := manager.(interface {
				SetTransitionIntent(func(context.Context, *chainhash.Hash, []uint32, []*transaction.Outpoint) error)
			}); ok {
				setter.SetTransitionIntent(coord.prepare(service))
			}
		}
	}

	// Wrap every lookup service so OutputAdmittedByTopic (lookup-notify) failures
	// are recorded in the health registry — surfaced via /status + `anvil doctor`
	// so the node flags its own indexing errors (e.g. the V1-BEEF parse bug an
	// external dev had to report twice) instead of only logging them. Reassigning
	// existing map keys during range is safe (no keys added/removed).
	// detachedLookup goes outside it so that no notification the engine makes
	// can be cancelled part-way through a commit (detached.go).
	indexState := newBuiltinIndexState(cfg.Storage, cfg.LookupIndexMarkerDir, health.Default)
	for name, svc := range lookupServices {
		counted := countingLookup{inner: svc, reg: health.Default, index: indexState, completion: completion, spent: spentEventFor(name, cfg)}
		// Built-in service and manager names share the same suffix.
		if suffix, ok := strings.CutPrefix(name, "ls_"); ok {
			if topic := "tm_" + suffix; indexState.topics[topic] != nil {
				counted.builtinTopic = topic
			}
		}
		lookupServices[name] = wrapLookup(name, counted)
	}
	broadcaster := cfg.Broadcaster
	if broadcaster != nil && cfg.Sidecars != nil {
		broadcaster = &submitBroadcaster{inner: broadcaster}
		for name, manager := range managers {
			managers[name] = broadcastTopicManager{manager}
		}
	}

	// The engine sees storage through detachedStorage, so a submit deadline
	// cannot stop a commit part-way (detached.go).
	// headers.Store satisfies chaintracker.ChainTracker directly
	// (IsValidRootForHeight + CurrentHeight at the expected signatures);
	// no adapter needed.
	eng := engine.NewEngine(&engine.Config{
		Managers:          managers,
		LookupServices:    lookupServices,
		Storage:           detachedStorage{inner: store, coord: coord, completion: completion, beefCaps: cfg.declaredBEEFCaps, sidecars: cfg.Sidecars},
		ChainTracker:      cfg.HeadersStore,
		HostingURL:        cfg.HostingURL,
		Advertiser:        cfg.Advertiser,
		SyncConfiguration: cfg.SyncConfiguration,
		SHIPTrackers:      cfg.SHIPTrackers,
		SLAPTrackers:      cfg.SLAPTrackers,
		LookupResolver:    cfg.LookupResolver,
		Broadcaster:       broadcaster,
	})
	if cfg.BeforeCompletionBoot != nil {
		cfg.BeforeCompletionBoot(eng)
	}
	completion.resumeOwedOnBoot(eng)
	return eng, nil
}
