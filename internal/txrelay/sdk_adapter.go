package txrelay

import (
	"context"
	"log/slog"
	"sync/atomic"

	"github.com/BSVanon/Anvil/internal/errclass"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// SDKBroadcaster adapts Anvil's *Broadcaster to the canonical
// transaction.Broadcaster interface from
// bsv-blockchain/go-sdk/transaction. Used by the v3 overlay engine's
// federation pipeline (engine.go:568 broadcastIfNeeded) so admitted
// transactions — including SHIP/SLAP advertisements — propagate
// outbound after local admission.
//
// Admission-success semantics
// --------------------------
//
// The upstream engine treats broadcaster failure as a fatal Submit
// error: engine.go:377 calls broadcastIfNeeded BEFORE commitAdmittedOutputs
// (engine.go:580), so any *BroadcastFailure aborts the submit and
// admission never commits. Anvil deliberately does NOT want that
// coupling — operators running without ARC, or with ARC temporarily
// failing, must still be able to admit transactions and serve them via
// the local mempool + mesh + federation. The right success boundary is
// LOCAL ADMISSION (BroadcastRaw → local mempool, always succeeds for a
// valid tx), and ARC propagation is best-effort: failures are logged
// but never surface as Broadcast errors.
// caught the original implementation conflating ARC availability with
// admission success.
//
// Failure modes mapped to canonical types:
//
//   - Local mempool admission fails (malformed tx, full mempool, etc.)
//     → BroadcastFailure. This is a real reason to abort the engine's
//     Submit because the tx couldn't even be staged.
//   - ARC unconfigured                  → log + Success (local-only OK).
//   - ARC submit fails (network, etc.)  → log + Success (local-only OK).
//   - ARC rejects (DOUBLE_SPEND, etc.)  → log + Success (the local
//     mempool already accepted; we trust the local admit even when ARC
//     disagrees so the engine doesn't refuse admits that conflict with
//     ARC's view of the mempool). Operators see the ARC status in the
//     logs and via BroadcastResult metrics.
type SDKBroadcaster struct {
	inner       *Broadcaster
	logger      *slog.Logger
	skipped     atomic.Uint64
	lastSkipLog atomic.Int64
	journaled   atomic.Pointer[func(string) bool]
}

// NewSDKBroadcaster wraps an Anvil Broadcaster for use by go-sdk
// consumers. Caller retains ownership of the inner broadcaster; the
// adapter uses the package's fixed worker pool and adds no caller-owned
// lifecycle.
func NewSDKBroadcaster(inner *Broadcaster) *SDKBroadcaster {
	return &SDKBroadcaster{inner: inner, logger: slog.Default()}
}

// SetJournaled identifies transactions whose durable poster owns this walk.
// The engine may still admit those transactions to its overlay storage.
func (a *SDKBroadcaster) SetJournaled(check func(string) bool) {
	a.journaled.Store(&check)
}

// NewSDKBroadcasterWithLogger lets callers (tests, multi-tenant boots)
// supply a structured logger instead of slog.Default().
func NewSDKBroadcasterWithLogger(inner *Broadcaster, logger *slog.Logger) *SDKBroadcaster {
	if logger == nil {
		logger = slog.Default()
	}
	return &SDKBroadcaster{inner: inner, logger: logger}
}

// Compile-time assertion that SDKBroadcaster satisfies the canonical
// go-sdk interface. Breaks the build if go-sdk adds a method or
// changes a signature.
var _ transaction.Broadcaster = (*SDKBroadcaster)(nil)

// Broadcast forwards a canonical *transaction.Transaction through
// Anvil's broadcaster, returning the canonical success / failure pair.
func (a *SDKBroadcaster) Broadcast(tx *transaction.Transaction) (*transaction.BroadcastSuccess, *transaction.BroadcastFailure) {
	return a.BroadcastCtx(context.Background(), tx)
}

// BroadcastCtx performs local admission synchronously. External propagation
// deliberately outlives the caller's context: queued work receives its own
// bounded walk context so a disconnected overlay caller cannot cancel it.
func (a *SDKBroadcaster) BroadcastCtx(_ context.Context, tx *transaction.Transaction) (*transaction.BroadcastSuccess, *transaction.BroadcastFailure) {
	if a == nil || a.inner == nil {
		return nil, &transaction.BroadcastFailure{
			Code:        "broadcaster-nil",
			Description: "txrelay.SDKBroadcaster: nil inner broadcaster",
		}
	}
	if tx == nil {
		return nil, &transaction.BroadcastFailure{
			Code:        "tx-nil",
			Description: "txrelay.SDKBroadcaster: nil transaction",
		}
	}

	txid := tx.TxID().String()
	if check := a.journaled.Load(); check != nil && *check != nil && (*check)(txid) {
		return &transaction.BroadcastSuccess{Txid: txid}, nil
	}
	raw := tx.Bytes()

	// ARC needs the transaction in EXTENDED FORMAT (BIP-239 / EF): each input
	// annotated with its source locking script + satoshis. A bare raw tx makes
	// ARC try to fetch the parents itself, and when it can't it rejects with
	// "460 Missing input scripts: ... parent transaction not found" (the failure
	// an app reported). The submitted BEEF carries those parents — the engine's
	// own SPV verification depends on them — so tx.EF() can build EF here. We
	// compute it synchronously (before the goroutine) so the goroutine captures
	// an immutable byte snapshot and never races the engine's continued use of
	// tx. EF carries a 0x0000EF marker so ARC auto-detects it; if a parent is
	// genuinely absent we fall back to raw — no worse than before, still
	// best-effort.
	arcWire := raw
	if ef, efErr := tx.EF(); efErr == nil {
		arcWire = ef
	} else if a.logger != nil {
		a.logger.Debug("ARC: extended format unavailable, sending raw tx",
			"error_class", errclass.ErrorClass(efErr), "reason", rawFallbackReason(efErr))
	}

	// Local mempool admission — the canonical success boundary.
	// BroadcastRaw adds to the local mempool + mesh-announces; only
	// fails for malformed tx bytes (which a *Transaction by definition
	// shouldn't have). A real local-admit failure is the right reason
	// to surface BroadcastFailure and abort the engine's submit.
	localResult, err := a.inner.BroadcastRaw(raw)
	if err != nil {
		return nil, &transaction.BroadcastFailure{
			Code:        "local-admit-failed",
			Description: err.Error(),
		}
	}
	if localResult == nil {
		return nil, &transaction.BroadcastFailure{
			Code:        "local-admit-no-result",
			Description: "BroadcastRaw returned no result",
		}
	}

	// ARC propagation is best-effort AND queued. The engine calls
	// this synchronously inside Submit (before admission is signalled), so a
	// slow or unreachable ARC must never add latency to — let alone hang —
	// /overlay/submit. The tx is already in the local mempool; ARC
	// failures/rejections are logged only and do not affect admission. Running
	// the fixed worker queue keeps admission independent of upstream health.
	a.enqueuePropagation(arcWire)

	return &transaction.BroadcastSuccess{
		Txid:    localResult.TxID,
		Message: localResult.Message,
	}, nil
}

// SkippedPropagations is the number of external propagation attempts dropped
// because the bounded worker queue was full. Local admission still succeeded.
func (a *SDKBroadcaster) SkippedPropagations() uint64 {
	if a == nil {
		return 0
	}
	return a.skipped.Load()
}
