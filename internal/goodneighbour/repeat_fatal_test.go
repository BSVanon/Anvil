package goodneighbour

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestRepeatHandlerNeverSuppressesFatalLine(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	var buf bytes.Buffer
	h := NewRepeatHandler(slog.NewTextHandler(&buf, nil), 2)
	h.now = func() time.Time { return now }
	l := slog.New(h)
	for i := 0; i < 5; i++ {
		l.Error("api server: boom")
	}
	if got := strings.Count(buf.String(), "api server: boom"); got != 2 {
		t.Fatalf("ordinary lines written = %d, want 2", got)
	}
	l.ErrorContext(WithFatal(context.Background()), "api server: boom")
	if got := strings.Count(buf.String(), "api server: boom"); got != 3 {
		t.Fatalf("fatal line was suppressed: written = %d, want 3", got)
	}
}

func TestRepeatHandlerFlushSummariesWritesCurrentMinute(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	var buf bytes.Buffer
	h := NewRepeatHandler(slog.NewTextHandler(&buf, nil), 1)
	h.now = func() time.Time { return now }
	l := slog.New(h)
	l.Info("peer failed")
	l.Info("peer failed")
	l.Info("peer failed")
	if strings.Contains(buf.String(), "suppressed") {
		t.Fatal("summary written before the minute ended")
	}
	h.FlushSummaries(context.Background())
	if !strings.Contains(buf.String(), "suppressed 2 similar lines") {
		t.Fatalf("missing flushed summary: %q", buf.String())
	}
	before := buf.Len()
	h.FlushSummaries(context.Background())
	if buf.Len() != before {
		t.Fatal("summary written twice")
	}
}
