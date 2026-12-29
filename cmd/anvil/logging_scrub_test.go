package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/logsetup"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
)

func TestLoggingScrubKeepsCancellationAndRepeatBehavior(t *testing.T) {
	pc := reflect.ValueOf((*engine.Engine).Lookup).Pointer() + 1
	for _, level := range []slog.Level{slog.LevelInfo, slog.LevelDebug} {
		t.Run(level.String(), func(t *testing.T) {
			var out bytes.Buffer
			logger, repeats := logsetup.New(&out, level, 1)
			emit := func(message string, err error) {
				record := slog.NewRecord(time.Now(), slog.LevelError, message, pc)
				record.Add("error", err)
				if err := logger.Handler().Handle(t.Context(), record); err != nil {
					t.Fatal(err)
				}
			}
			emit("failed to find output in Lookup", context.Canceled)
			for range 3 {
				emit("lookup service failed", errors.New("client_private_error_value"))
			}
			top := repeats.Top()
			repeats.FlushSummaries(t.Context())
			got := out.String()
			if strings.Contains(got, "client_private_error_value") ||
				strings.Count(got, `level=ERROR msg="lookup service failed" error_class=other`) != 1 ||
				!strings.Contains(got, `level=ERROR msg="suppressed 2 similar lines"`) {
				t.Errorf("unexpected repeat output: %s", got)
			}
			if len(top) != 1 || top[0].Count != 3 || top[0].Template != "lookup service failed" {
				t.Errorf("unexpected repeat counts: %+v", top)
			}
			if hasCancel := strings.Contains(got, `level=DEBUG msg="failed to find output in Lookup" error_class=canceled`); hasCancel != (level == slog.LevelDebug) ||
				strings.Contains(got, `level=ERROR msg="failed to find output in Lookup"`) {
				t.Errorf("unexpected cancellation output at %v: %s", level, got)
			}
		})
	}
}

func TestLoggingScrubWithholdsRepeatTemplateText(t *testing.T) {
	var out bytes.Buffer
	logger, repeats := logsetup.New(&out, slog.LevelInfo, 20)
	pc := reflect.ValueOf((*engine.Engine).Lookup).Pointer() + 1
	for _, message := range []string{"unexpected first request value", "unexpected second request value"} {
		for range 2 {
			record := slog.NewRecord(time.Now(), slog.LevelInfo, message, pc)
			if err := logger.Handler().Handle(t.Context(), record); err != nil {
				t.Fatal(err)
			}
		}
	}
	top := repeats.Top()
	if len(top) != 2 {
		t.Fatalf("want two separate repeat counts, got %+v", top)
	}
	for _, line := range top {
		if line.Template != "dependency log withheld" || line.Count != 2 {
			t.Errorf("unexpected operator-facing repeat template: %+v", line)
		}
	}
}
