package goodneighbour

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/logaddr"
)

// StandardLogWriter sends standard-library log output through the same repeat
// handler as slog. The caller's package lets downstream handlers distinguish
// daemon logs from dependency logs.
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
	pc := standardLogPC()
	if heading, stack, ok := bytes.Cut(p, []byte("\n")); w.buf == "" && ok &&
		string(heading) == logaddr.HTTPPanicHeading && bytes.HasPrefix(stack, []byte("goroutine ")) {
		// logaddr writes the sanitized heading and stack in one log.Print.
		w.writeRecord(pc, logaddr.HTTPPanicHeading, slog.String("stack", string(bytes.TrimRight(stack, "\n"))))
		return len(p), nil
	}
	w.buf += string(p)
	for {
		line, rest, found := strings.Cut(w.buf, "\n")
		if !found {
			break
		}
		w.buf = rest
		w.writeRecord(pc, line)
	}
	return len(p), nil
}

func (w *StandardLogWriter) writeRecord(pc uintptr, line string, attrs ...slog.Attr) {
	ctx := context.Background()
	if w.logger != nil && line != "" && w.logger.Enabled(ctx, slog.LevelInfo) {
		r := slog.NewRecord(time.Now(), slog.LevelInfo, line, pc)
		r.AddAttrs(attrs...)
		_ = w.logger.Handler().Handle(ctx, r)
	}
}

func standardLogPC() uintptr {
	var pcs [16]uintptr
	n := runtime.Callers(2, pcs[:]) // start at StandardLogWriter.Write
	frames := runtime.CallersFrames(pcs[:n])
	writer, more := frames.Next()
	inLog := false
	for more {
		var frame runtime.Frame
		frame, more = frames.Next()
		if strings.HasPrefix(frame.Function, "log.") {
			inLog = true
		} else if inLog {
			return frame.PC + 1
		}
	}
	return writer.PC + 1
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
