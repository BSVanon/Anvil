package logsetup

import (
	"io"
	"log/slog"

	"github.com/BSVanon/Anvil/internal/goodneighbour"
	"github.com/BSVanon/Anvil/internal/overlay/enginelog"
)

// New builds the process log chain without changing the process defaults.
func New(w io.Writer, level slog.Level, repeatLimit int) (*slog.Logger, *goodneighbour.RepeatHandler) {
	handler := slog.NewTextHandler(w, &slog.HandlerOptions{Level: level})
	repeats := goodneighbour.NewRepeatHandler(enginelog.Wrap(handler), repeatLimit).
		WithRecordLevel(enginelog.OutsideHostLevel)
	return slog.New(repeats), repeats
}
