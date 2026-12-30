// Package enginelog handles expected Error records
// the overlay engine (github.com/bsv-blockchain/go-overlay-services) emits:
// storage lookups whose contexts were cancelled or timed out, and its
// SyncAdvertisements create call (engine.go:962) while Anvil's advertisement
// mint gate is paused. The engine logs these itself, at its own call sites,
// using log/slog's package-level functions — there is no logger field on its
// Engine type to configure instead — so the only way to change how one of its
// messages is handled is to install the handler every slog call in the process
// ends up at.
package enginelog

import (
	"context"
	"errors"
	"log"
	"log/slog"
	"strings"

	"github.com/BSVanon/Anvil/internal/overlay/overlayctx"
)

// ErrAdvertMintPaused is returned when an advertisement create is intentionally
// paused by Anvil's mint gate.
var ErrAdvertMintPaused = errors.New("advertisement mint paused")

// OutsideHostLevel lowers the SDK's remote lookup and GASP failures before
// repeat counting. Cancellation records still go through Wrap at their original level.
func OutsideHostLevel(r slog.Record) slog.Level {
	if r.Level == slog.LevelError &&
		(r.Message == "Error querying host" || r.Message == "RequestNode failed" || strings.HasPrefix(r.Message, "Error querying tracker: ")) &&
		!isCancellation(r) {
		return slog.LevelWarn
	}
	return r.Level
}

// Wrap returns inner with one change: an Error record whose "error" attribute
// is, or wraps, context.Canceled, context.DeadlineExceeded, or
// ErrAdvertMintPaused from the engine's exact SyncAdvertisements create message
// is downgraded to Debug before inner sees it, and dropped entirely when inner
// would not show a Debug record anyway (the default, with no verbose logging
// turned on). Every other record passes through exactly as inner would have
// handled it, at its original level.
//
// This exists because a client that simply disconnects, or whose request
// context Anvil itself cancels at a deadline, reaches the engine's storage
// calls as a cancelled or expired context — ordinary and entirely the
// client's own choice, not a storage fault — and the engine logs that at
// Error on every occurrence it sees (go-overlay-services v1.3.1,
// engine.go:766, :846, :1233 and :1261: "failed to find output in
// Lookup", "... in GetUTXOHistory", "... for topic in
// ProvideForeignSyncResponse", "... in ProvideForeignGASPNode"). Nothing
// before this package rate-limits or classifies it, and nothing about the
// overlay routes that reach these calls does either, so any client that
// opens a lookup and disconnects before it answers can make the process
// log an Error line. A genuine storage failure carries a different error
// value and keeps its Error level and is unaffected.
func Wrap(inner slog.Handler) slog.Handler {
	return &quietCancel{inner: inner}
}

// Install wraps the process's current default slog handler with Wrap and
// installs the result as the new default (slog.SetDefault), then returns
// it. Every logger anything in the process gets from slog.Default() from
// this point on, including go-overlay-services' own package-level calls,
// sees the wrapped behavior. Called once, early in main, before the
// overlay engine or anything that might log through it is built.
//
// slog.SetDefault also points the log package's output at the new handler,
// but the default handler it wraps writes through the log package, so every
// log call would come back into itself and wait forever on the log
// package's lock at the first log line. Install puts the log package's own
// writer and flags back afterwards, so both write where they did before.
func Install() *slog.Logger {
	out, flags := log.Writer(), log.Flags()
	slog.SetDefault(slog.New(Wrap(slog.Default().Handler())))
	log.SetOutput(out)
	log.SetFlags(flags)
	return slog.Default()
}

type quietCancel struct {
	inner slog.Handler
}

func (h *quietCancel) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}

func (h *quietCancel) Handle(ctx context.Context, r slog.Record) error {
	if err := recordError(r); errors.Is(err, overlayctx.ErrAppliedInFlight) {
		if !onlyAppliedFence(err) {
			return h.inner.Handle(ctx, r)
		}
		// The pinned engine logs at the storage call site, and again at
		// its advertisement boundary. Keep the first classified record.
		switch r.Message {
		case "failed to insert outputs", "failed to mark UTXOs as spent":
			r = slog.NewRecord(r.Time, r.Level, "overlay submit hit the applied fence", r.PC)
			r.AddAttrs(slog.String("error_class", "applied_in_flight"))
			return h.inner.Handle(ctx, r)
		default:
			return nil
		}
	}

	if r.Level == slog.LevelError && shouldDowngrade(r) {
		r.Level = slog.LevelDebug
		if !h.inner.Enabled(ctx, slog.LevelDebug) {
			return nil // the inner handler's own level would drop this anyway
		}
	}
	return h.inner.Handle(ctx, r)
}

func onlyAppliedFence(err error) bool {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		children := joined.Unwrap()
		if len(children) == 0 {
			return false
		}
		for _, child := range children {
			if !onlyAppliedFence(child) {
				return false
			}
		}
		return true
	}
	if child := errors.Unwrap(err); child != nil {
		return onlyAppliedFence(child)
	}
	return errors.Is(err, overlayctx.ErrAppliedInFlight)
}

func shouldDowngrade(r slog.Record) bool {
	return isCancellation(r) ||
		(r.Message == "failed to create SHIP/SLAP advertisements" && errors.Is(recordError(r), ErrAdvertMintPaused))
}

func (h *quietCancel) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &quietCancel{inner: h.inner.WithAttrs(attrs)}
}

func (h *quietCancel) WithGroup(name string) slog.Handler {
	return &quietCancel{inner: h.inner.WithGroup(name)}
}

// isCancellation reports whether r carries an "error" attribute holding an
// error that is, or wraps, context.Canceled or context.DeadlineExceeded.
// Every cited call site logs its error under this exact key.
func isCancellation(r slog.Record) bool {
	err := recordError(r)
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// recordError returns the error carried under the exact key used by the
// overlay engine's calls.
func recordError(r slog.Record) error {
	var found error
	r.Attrs(func(a slog.Attr) bool {
		if a.Key != "error" {
			return true // keep looking
		}
		found, _ = a.Value.Any().(error)
		return false // "error" found (matching or not): stop
	})
	return found
}
