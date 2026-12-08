// Package logquiet marks a context whose work must not put transaction
// identifiers into info or warn log lines. A background task that logs
// counts only (the wallet reconciler) marks its context; code it calls that
// would log a txid or an outpoint at info level or above checks the mark and
// logs that line at debug instead. Unmarked contexts log as before.
package logquiet

import (
	"context"
	"log/slog"
)

type quietKey struct{}

// With returns ctx marked quiet.
func With(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, quietKey{}, true)
}

// Quiet reports whether ctx is marked quiet.
func Quiet(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	quiet, _ := ctx.Value(quietKey{}).(bool)
	return quiet
}

// Detached returns a context with no deadline and no cancellation that
// carries ctx's mark: for shared work that outlives any one caller.
func Detached(ctx context.Context) context.Context {
	if Quiet(ctx) {
		return With(context.Background())
	}
	return context.Background()
}

// Level is the level for a line that names a transaction: debug when ctx is
// quiet and level is info or above, otherwise level.
func Level(ctx context.Context, level slog.Level) slog.Level {
	if level >= slog.LevelInfo && Quiet(ctx) {
		return slog.LevelDebug
	}
	return level
}
