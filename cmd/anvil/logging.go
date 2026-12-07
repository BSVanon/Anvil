package main

import (
	"log"
	"log/slog"

	"github.com/BSVanon/Anvil/internal/goodneighbour"
	"github.com/BSVanon/Anvil/internal/overlay/enginelog"
)

// installEngineLog downgrades the overlay engine's own cancelled-read
// Error logging to Debug (see internal/overlay/enginelog) and returns the
// resulting default logger — the same value slog.Default() returns from
// this point on, which is what every constructor below takes as its own
// logger.
func installEngineLog(repeatLimit int) (*slog.Logger, *goodneighbour.RepeatHandler) {
	// Do not build on slog's default handler: it writes through package log,
	// which would recurse once package log is routed through the repeat handler.
	// Capture its destination first and give slog a direct text handler instead.
	out := log.Writer()
	repeats := goodneighbour.NewRepeatHandler(enginelog.Wrap(slog.NewTextHandler(out, nil)), repeatLimit)
	logger := slog.New(repeats)
	slog.SetDefault(logger)
	engineRepeats = repeats
	log.SetOutput(goodneighbour.NewStandardLogWriter(logger))
	// The slog handler stamps each line, so the standard logger adds no second timestamp.
	log.SetFlags(0)
	return logger, repeats
}
