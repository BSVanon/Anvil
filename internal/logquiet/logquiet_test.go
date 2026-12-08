package logquiet

import (
	"context"
	"log/slog"
	"testing"
	"time"
)

func TestQuietMarkAndLevel(t *testing.T) {
	plain := context.Background()
	if Quiet(plain) || Quiet(nil) || Level(plain, slog.LevelWarn) != slog.LevelWarn {
		t.Fatal("an unmarked context is not quiet")
	}
	quiet := With(plain)
	if !Quiet(quiet) {
		t.Fatal("a marked context is quiet")
	}
	for _, level := range []slog.Level{slog.LevelInfo, slog.LevelWarn, slog.LevelError} {
		if Level(quiet, level) != slog.LevelDebug {
			t.Fatalf("level %v is not demoted", level)
		}
	}
	if Level(quiet, slog.LevelDebug) != slog.LevelDebug {
		t.Fatal("debug stays debug")
	}
}

func TestDetachedKeepsOnlyTheMark(t *testing.T) {
	ctx, cancel := context.WithTimeout(With(context.Background()), time.Millisecond)
	cancel()
	detached := Detached(ctx)
	if !Quiet(detached) || detached.Err() != nil {
		t.Fatal("a detached context keeps the mark and drops the cancellation")
	}
	if _, ok := detached.Deadline(); ok {
		t.Fatal("a detached context has no deadline")
	}
	if Quiet(Detached(context.Background())) {
		t.Fatal("an unmarked context stays unmarked")
	}
}
