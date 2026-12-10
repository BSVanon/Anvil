package wallet

import (
	"context"
	"log/slog"
	"sync/atomic"

	"github.com/BSVanon/Anvil/internal/logquiet"
)

// The reconciler logs counts only at info level and above: no txids, amounts
// or addresses. The toolbox and the wallet services log a line per
// transaction, some at warn with the txid ("Double spend confirmed - failing
// the tx"). A reconciler cycle marks its context, and the handler below, put
// on both loggers, counts each marked line at info or above and passes it on
// at debug, so the cycle's own info line carries the count instead. Unmarked
// lines pass through unchanged.

type reconcileMarkKey struct{}

// withReconcileMark marks ctx as a reconciler cycle's, and log-quiet
// (internal/logquiet), so code outside this package that would log a txid or
// an outpoint at info or warn logs that line at debug instead.
func withReconcileMark(ctx context.Context) context.Context {
	return logquiet.With(context.WithValue(ctx, reconcileMarkKey{}, true))
}

func reconcileMarked(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	marked, _ := ctx.Value(reconcileMarkKey{}).(bool)
	return marked
}

// reconcileLineCounter counts the marked lines the handler demoted.
type reconcileLineCounter struct{ n atomic.Int64 }

func (c *reconcileLineCounter) load() int64 {
	if c == nil {
		return 0
	}
	return c.n.Load()
}

// quietLineCounter counts lines demoted for one non-reconcile quiet operation.
type quietLineCounter struct{ n atomic.Int64 }

func (c *quietLineCounter) load() int64 {
	if c == nil {
		return 0
	}
	return c.n.Load()
}

type quietLineCounterKey struct{}

func withQuietLineCounter(ctx context.Context, lines *quietLineCounter) context.Context {
	return context.WithValue(ctx, quietLineCounterKey{}, lines)
}

func quietLines(ctx context.Context) *quietLineCounter {
	if ctx == nil {
		return nil
	}
	lines, _ := ctx.Value(quietLineCounterKey{}).(*quietLineCounter)
	return lines
}

type reconcileLogHandler struct {
	inner slog.Handler
	lines *reconcileLineCounter
}

func newReconcileLogger(base *slog.Logger, lines *reconcileLineCounter) *slog.Logger {
	if base == nil {
		base = slog.Default()
	}
	return slog.New(reconcileLogHandler{inner: base.Handler(), lines: lines})
}

func (h reconcileLogHandler) Enabled(ctx context.Context, level slog.Level) bool {
	if logquiet.Quiet(ctx) {
		return level >= slog.LevelInfo || h.inner.Enabled(ctx, slog.LevelDebug)
	}
	return h.inner.Enabled(ctx, level)
}

func (h reconcileLogHandler) Handle(ctx context.Context, record slog.Record) error {
	if !logquiet.Quiet(ctx) {
		return h.inner.Handle(ctx, record)
	}
	if record.Level >= slog.LevelInfo {
		if reconcileMarked(ctx) {
			h.lines.n.Add(1)
		} else if lines := quietLines(ctx); lines != nil {
			lines.n.Add(1)
		}
		record.Level = slog.LevelDebug
	}
	if !h.inner.Enabled(ctx, record.Level) {
		return nil
	}
	return h.inner.Handle(ctx, record)
}

func (h reconcileLogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return reconcileLogHandler{inner: h.inner.WithAttrs(attrs), lines: h.lines}
}

func (h reconcileLogHandler) WithGroup(name string) slog.Handler {
	return reconcileLogHandler{inner: h.inner.WithGroup(name), lines: h.lines}
}
