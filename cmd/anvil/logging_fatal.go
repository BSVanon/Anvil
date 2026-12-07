package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"

	"github.com/BSVanon/Anvil/internal/goodneighbour"
)

// engineRepeats is the node's repeat handler, set by installEngineLog.
var engineRepeats *goodneighbour.RepeatHandler

// flushEngineLog writes any "suppressed N" summary still owed.
func flushEngineLog() {
	if engineRepeats != nil {
		engineRepeats.FlushSummaries(context.Background())
	}
}

// fatalf logs the last line before exit and exits 1, like log.Fatalf, except
// the repeat limiter can never suppress the line and owed summaries are written.
func fatalf(format string, args ...any) {
	slog.Default().ErrorContext(goodneighbour.WithFatal(context.Background()), fmt.Sprintf(format, args...))
	flushEngineLog()
	os.Exit(1)
}
