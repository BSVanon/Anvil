// Package legacyshim translates Anvil's legacy /overlay/{submit,query,
// topics,services} HTTP surface into calls against the canonical v3
// engine (`go-overlay-services`). It is an indefinite app-layer adapter:
// apps that haven't migrated to canonical /submit + /lookup keep working
// against /overlay/* while the canonical engine is the only data source
// underneath.
//
// This package handles only the four legacy *overlay protocol* routes. The
// mesh-discovery routes that
// share the /overlay/ URL prefix — /overlay/lookup, /overlay/register,
// /overlay/deregister — are NOT in scope; they live in internal/api/
// server.go and stay registered there indefinitely (they have no
// canonical equivalent because they're Anvil-mesh-specific).
//
// Retire this package only after telemetry shows no /overlay/{submit,query}
// traffic for 30 days.
package legacyshim

import (
	"context"
	"encoding/json"

	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// overlayEngine is the subset of *engine.Engine the shim depends on. It is an
// interface (rather than the concrete *engine.Engine) so the submit path can be
// tested against a slow/hanging engine — proving /overlay/submit returns within
// its grace window even when cross-node propagation blocks. The canonical
// *engine.Engine satisfies this exactly.
type overlayEngine interface {
	Submit(ctx context.Context, taggedBEEF overlay.TaggedBEEF, mode engine.SumbitMode, onSteakReady engine.OnSteakReady) (overlay.Steak, error)
	Lookup(ctx context.Context, question *lookup.LookupQuestion) (*lookup.LookupAnswer, error)
	ListTopicManagers() map[string]*overlay.MetaData
	ListLookupServiceProviders() map[string]*overlay.MetaData
}

// Shim owns the legacy HTTP handlers. It is constructed once at boot
// and wraps the canonical engine + a per-lookup-service parser table
// used to reconstruct the legacy AdmittedOutput.Metadata field from the
// BEEF the canonical engine returns. Without that table the shim would
// have to drop Metadata entirely, which would break legacy discovery clients.
type Shim struct {
	Engine overlayEngine

	// Parsers maps lookup-service name → ScriptParser that recovers the
	// per-output metadata Anvil legacy callers expect on
	// LookupAnswer.Outputs[i].Metadata. The defaults from the topics
	// package are wired in by BuiltinParsers().
	Parsers map[string]ScriptParser

	// Metadata supplies stored declaration metadata, whose values cannot be
	// reconstructed from a locking script alone.
	Metadata map[string]func(*transaction.Outpoint) (json.RawMessage, bool, error)

	// ServiceTopics maps lookup-service name → list of topic names that
	// service indexes. Surfaced on GET /overlay/services per the legacy
	// contract (internal/overlay/handlers.go:135-143) and the TS SDK
	// public type, which both include a required `topics` array. Wired
	// by BuiltinServiceTopics() for Anvil's canonical built-in services;
	// boot code may override for custom deployments.
	ServiceTopics map[string][]string

	// MaxBodyBytes, when positive, lowers the legacy routes' body caps to
	// it. Zero keeps routeguard's caps, the canonical routes' own:
	// routeguard.MaxBEEFBody for /overlay/submit and routeguard.MaxJSONBody
	// for /overlay/query.
	MaxBodyBytes int64

	// Guard bounds the heap, verification CPU and connection time the
	// routes may take. Nil uses routeguard.Default, which every overlay
	// route in the process shares.
	Guard *routeguard.Guard

	// SyncStatus, when set, makes /overlay/query emit X-Overlay-* readiness
	// headers describing how current + complete this node's federation-synced
	// view is. A lookup is local-only, so a 200-empty answer is only trustworthy
	// as "genuinely absent" once the node has completed at least one federation
	// sync; these headers let a caller (e.g. a wallet gating a funds decision)
	// tell "ready + absent" from "not ready yet" atomically with the answer.
	// Nil ⇒ no headers emitted (unchanged legacy behaviour).
	SyncStatus func() OverlaySyncStatus
	TopicSync  *gaspstatus.LookupReadiness
}

// OverlaySyncStatus is a snapshot of this node's federation-sync state, surfaced
// as X-Overlay-* response headers on /overlay/query. GASPEnabled reports whether
// federation sync is wired+running; GASPInitialDone whether at least one sync has
// completed; GASPLastSyncUnix the last successful sync (0 = never); and
// GASPIntervalSecs the configured cadence (for a caller's freshness gate, e.g.
// treat the view as stale when now - GASPLastSyncUnix exceeds 2×GASPIntervalSecs).
type OverlaySyncStatus struct {
	GASPEnabled      bool
	GASPInitialDone  bool
	GASPLastSyncUnix int64
	GASPIntervalSecs int
}

// ScriptParser is the function signature for a single topic's
// locking-script parser. It receives the raw script bytes of an admitted
// output and returns a JSON blob suitable for the legacy
// LookupAnswer.Outputs[i].Metadata field. Returning nil with a nil error
// means "not a relevant script" — the shim treats that as "no metadata
// available" and omits the field rather than failing the whole query.
type ScriptParser func(scriptBytes []byte) (json.RawMessage, error)
