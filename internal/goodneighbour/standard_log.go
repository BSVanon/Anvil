package goodneighbour

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"sync"
)

// StandardLogWriter sends standard-library log output through the same repeat
// handler as slog. The line reaches the output unchanged; the repeat handler
// normalises it only to build its counting key.
type StandardLogWriter struct {
	mu     sync.Mutex
	buf    string
	logger *slog.Logger
}

var _ io.Writer = (*StandardLogWriter)(nil)

func NewStandardLogWriter(logger *slog.Logger) *StandardLogWriter {
	return &StandardLogWriter{logger: logger}
}

func (w *StandardLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf += string(p)
	for {
		line, rest, found := strings.Cut(w.buf, "\n")
		if !found {
			break
		}
		w.buf = rest
		if w.logger != nil && line != "" {
			w.logger.Info(line)
		}
	}
	return len(p), nil
}

func (w *StandardLogWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.buf != "" && w.logger != nil {
		w.logger.Info(w.buf)
		w.buf = ""
	}
}

// LogStandard is the small adapter used by tests and non-global loggers.
func LogStandard(h *RepeatHandler, line string) error {
	if h == nil {
		return nil
	}
	return h.ObserveStandard(context.Background(), line)
}
