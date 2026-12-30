package main

import (
	"context"
	"log/slog"
	"os"

	"github.com/BSVanon/Anvil/internal/errclass"
	"github.com/BSVanon/Anvil/internal/goodneighbour"
	"github.com/BSVanon/Anvil/internal/netguard"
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
func fatalf(message, errorClass string, counts ...slog.Attr) {
	attrs := append([]slog.Attr{slog.String("error_class", errorClass)}, counts...)
	slog.Default().LogAttrs(goodneighbour.WithFatal(context.Background()), slog.LevelError, message, attrs...)
	flushEngineLog()
	os.Exit(1)
}

func fatalError(message string, err error, counts ...slog.Attr) {
	attrs := append([]slog.Attr{fixedReasonAttr(err)}, counts...)
	fatalf(message, netguard.ErrorClass(err), attrs...)
}

func fatalConfigError(message string, err error) {
	reason := fixedReasonAttr(err)
	if reason.Key == "" {
		message += ". Run anvil doctor with the same -config to see the full error on the terminal."
	}
	fatalf(message, netguard.ErrorClass(err), reason)
}

func warnStartupError(logger *slog.Logger, message string, err error) {
	logger.LogAttrs(context.Background(), slog.LevelWarn, message,
		slog.String("error_class", netguard.ErrorClass(err)), fixedReasonAttr(err))
}

func fixedReasonAttr(err error) slog.Attr {
	if reason := errclass.Reason(err); reason != "" {
		return slog.String("reason", reason)
	}
	return slog.Attr{}
}
