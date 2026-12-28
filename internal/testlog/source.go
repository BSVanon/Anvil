package testlog

import (
	"context"
	"log/slog"
	"runtime"
	"strings"
	"sync"
)

// sourceWriter preserves the exact bytes from the production log chain and
// indexes the writes made synchronously by Anvil's slog records.
type sourceWriter struct {
	mu       sync.Mutex
	log      strings.Builder
	anvil    strings.Builder
	external strings.Builder
	owned    bool
}

func (w *sourceWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.owned {
		w.anvil.Write(p)
	} else {
		w.external.Write(p)
	}
	return w.log.Write(p)
}

func (w *sourceWriter) setOwned(owned bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.owned = owned
}

type sourceHandler struct {
	slog.Handler
	serial *sync.Mutex
	writer *sourceWriter
}

var _, testlogFile, _, _ = runtime.Caller(0)
var moduleDir = strings.TrimSuffix(testlogFile, "internal/testlog/source.go")

func (h sourceHandler) Handle(ctx context.Context, r slog.Record) error {
	h.serial.Lock()
	defer h.serial.Unlock()
	frame, _ := runtime.CallersFrames([]uintptr{r.PC}).Next()
	h.writer.setOwned(moduleDir != "" && strings.HasPrefix(frame.File, moduleDir) &&
		strings.HasPrefix(frame.Function, "github.com/BSVanon/Anvil/"))
	defer h.writer.setOwned(false)
	return h.Handler.Handle(ctx, r)
}

func (h sourceHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	h.Handler = h.Handler.WithAttrs(attrs)
	return h
}

func (h sourceHandler) WithGroup(name string) slog.Handler {
	h.Handler = h.Handler.WithGroup(name)
	return h
}
