package enginelog

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// recorder is a minimal slog.Handler that records every record it is
// handed, reporting minLevel from Enabled — just enough to drive
// quietCancel's logic without any real log destination.
type recorder struct {
	minLevel slog.Level
	records  []slog.Record
}

func (r *recorder) Enabled(_ context.Context, level slog.Level) bool { return level >= r.minLevel }
func (r *recorder) Handle(_ context.Context, rec slog.Record) error {
	r.records = append(r.records, rec)
	return nil
}
func (r *recorder) WithAttrs(_ []slog.Attr) slog.Handler { return r }
func (r *recorder) WithGroup(_ string) slog.Handler      { return r }

// TestWrap_DowngradesExpectedErrorsOnly proves both downgrade rules, including
// their Info-floor drop behavior and their Debug visibility.
func TestWrap_DowngradesExpectedErrorsOnly(t *testing.T) {
	cases := []struct {
		name        string
		message     string
		err         error
		wantDemoted bool
	}{
		{"context canceled", "failed to find output in Lookup", context.Canceled, true},
		{"context deadline exceeded", "failed to find output in Lookup", context.DeadlineExceeded, true},
		{"wrapped canceled", "failed to find output in Lookup", fmt.Errorf("storage: %w", context.Canceled), true},
		{"wrapped deadline exceeded", "failed to find output in Lookup", fmt.Errorf("storage: %w", context.DeadlineExceeded), true},
		{"mint gate", "failed to create SHIP/SLAP advertisements", ErrAdvertMintPaused, true},
		{"wrapped mint gate", "failed to create SHIP/SLAP advertisements", fmt.Errorf("create: %w", ErrAdvertMintPaused), true},
		{"other create failure", "failed to create SHIP/SLAP advertisements", errors.New("disk failure"), false},
		{"mint gate at another call site", "failed to submit SHIP/SLAP advertisements", ErrAdvertMintPaused, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := &recorder{minLevel: slog.LevelInfo}
			logger := slog.New(Wrap(rec))
			logger.Error(c.message, "outpoint", "abc:0", "error", c.err)
			if !c.wantDemoted {
				if len(rec.records) != 1 {
					t.Fatalf("got %d records, want 1 (an unrelated error keeps its Error level and reaches the inner handler)", len(rec.records))
				}
				if rec.records[0].Level != slog.LevelError {
					t.Errorf("level = %v, want Error", rec.records[0].Level)
				}
			} else if len(rec.records) != 0 {
				t.Fatalf("got %d records, want 0 (downgraded to Debug, which the inner handler's Info floor drops)", len(rec.records))
			}

			debugRec := &recorder{minLevel: slog.LevelDebug}
			slog.New(Wrap(debugRec)).Error(c.message, "error", c.err)
			if len(debugRec.records) != 1 {
				t.Fatalf("Debug handler got %d records, want 1", len(debugRec.records))
			}
			wantLevel := slog.LevelError
			if c.wantDemoted {
				wantLevel = slog.LevelDebug
			}
			if got := debugRec.records[0].Level; got != wantLevel {
				t.Errorf("Debug handler level = %v, want %v", got, wantLevel)
			}
		})
	}
}

// TestWrap_PassesThroughAtDebugWhenInnerShowsIt: a downgraded record is not
// unconditionally swallowed — when the inner handler is itself configured
// to show Debug (someone turned on verbose logging), it still gets there,
// correctly labelled.
func TestWrap_PassesThroughAtDebugWhenInnerShowsIt(t *testing.T) {
	rec := &recorder{minLevel: slog.LevelDebug}
	logger := slog.New(Wrap(rec))
	logger.Error("failed to find output in Lookup", "outpoint", "abc:0", "error", context.Canceled)
	if len(rec.records) != 1 {
		t.Fatalf("got %d records, want 1 (inner shows Debug, so the downgraded record should reach it)", len(rec.records))
	}
	if rec.records[0].Level != slog.LevelDebug {
		t.Errorf("level = %v, want Debug", rec.records[0].Level)
	}
}

// TestWrap_NoErrorAttrKeepsItsLevel: a record with nothing under "error"
// cannot be classified as a cancellation, so it is left exactly alone.
func TestWrap_NoErrorAttrKeepsItsLevel(t *testing.T) {
	rec := &recorder{minLevel: slog.LevelInfo}
	logger := slog.New(Wrap(rec))
	logger.Error("something else entirely", "foo", "bar")
	if len(rec.records) != 1 || rec.records[0].Level != slog.LevelError {
		t.Fatalf("got %d records (want exactly 1, at Error)", len(rec.records))
	}
}

// TestWrap_NonErrorLevelsUnaffected: the downgrade only ever applies to a
// record already at Error — Warn, Info and Debug pass through untouched
// even when they happen to carry a context-cancellation "error" value.
func TestWrap_NonErrorLevelsUnaffected(t *testing.T) {
	rec := &recorder{minLevel: slog.LevelInfo}
	logger := slog.New(Wrap(rec))
	logger.Warn("something at warn", "error", context.Canceled)
	if len(rec.records) != 1 || rec.records[0].Level != slog.LevelWarn {
		t.Fatalf("got %d records (want exactly 1, at Warn, unaffected)", len(rec.records))
	}
}

// TestWrap_WithAttrsAndWithGroupStillWrap: a handler slog derives via
// WithAttrs or WithGroup (every *slog.Logger built with With(...) or
// WithGroup(...) does this) must still carry the downgrade behavior, not
// just the handler returned by Wrap itself.
func TestWrap_WithAttrsAndWithGroupStillWrap(t *testing.T) {
	rec := &recorder{minLevel: slog.LevelInfo}
	h := Wrap(rec).WithAttrs([]slog.Attr{slog.String("component", "test")}).WithGroup("g")
	logger := slog.New(h)
	logger.Error("failed to find output in Lookup", "error", context.Canceled)
	if len(rec.records) != 0 {
		t.Fatalf("got %d records, want 0: a handler derived via WithAttrs/WithGroup must still downgrade and drop", len(rec.records))
	}
}

// TestInstallKeepsLogCallsWorking confirms installing the wrapped default
// does not make the log package recurse through its own output lock, while
// the installed slog logger still filters cancellation errors.
func TestInstallKeepsLogCallsWorking(t *testing.T) {
	var output bytes.Buffer
	previousDefault := slog.Default()
	previousWriter, previousFlags := log.Writer(), log.Flags()
	t.Cleanup(func() {
		slog.SetDefault(previousDefault)
		log.SetOutput(previousWriter)
		log.SetFlags(previousFlags)
	})
	log.SetOutput(&output)
	log.SetFlags(0)

	if got := Install(); got != slog.Default() {
		t.Fatal("Install did not return the installed default logger")
	}
	callWithin(t, func() { log.Printf("log line") })
	callWithin(t, func() { slog.Info("slog line") })
	slog.Error("cancelled error", "error", fmt.Errorf("lookup: %w", context.Canceled))
	slog.Error("genuine error", "error", errors.New("disk failure"))

	got := output.String()
	for _, line := range []string{"log line\n", "INFO slog line\n", "ERROR genuine error error=\"disk failure\"\n"} {
		if !strings.Contains(got, line) {
			t.Fatalf("log output %q does not contain %q", got, line)
		}
	}
	if strings.Contains(got, "cancelled error") {
		t.Fatalf("cancelled error reached the installed handler: %q", got)
	}
}

func callWithin(t *testing.T, call func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		call()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("log call did not return within two seconds")
	}
}
