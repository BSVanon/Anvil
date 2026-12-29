package logscrub

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
)

const sentinel = "client_private_value"

func fakeDependency(t *testing.T, h slog.Handler, message string, attrs ...slog.Attr) {
	t.Helper()
	// The engine method supplies a genuine dependency package PC. The record
	// can then carry deliberately adversarial fields independent of that method.
	pc := reflect.ValueOf((*engine.Engine).Lookup).Pointer() + 1
	record := slog.NewRecord(time.Time{}, slog.LevelError, message, pc)
	record.AddAttrs(attrs...)
	if err := h.Handle(t.Context(), record); err != nil {
		t.Fatal(err)
	}
}

func TestDependencyMessages(t *testing.T) {
	var out bytes.Buffer
	text := slog.NewTextHandler(&out, nil)
	h := Wrap(text)
	// Exercise the requested synthetic literal alongside a real pinned literal.
	const message = "failed to find output"
	h.(*handler).rules = readMessages("v0.0.0 example.invalid/fixture.go:1\t" + fmt.Sprintf("%q", message))
	for _, tc := range []struct {
		h       slog.Handler
		message string
		want    string
	}{
		{h, message, `level=ERROR msg="failed to find output" error_class=other`},
		{Wrap(text), "failed to find output in Lookup", `level=ERROR msg="failed to find output in Lookup" error_class=other`},
		{h, "unlisted dependency message", `level=ERROR msg="dependency log withheld" source=github.com/bsv-blockchain/go-overlay-services/pkg/core/engine`},
		{h, fmt.Sprintf("response: %s", sentinel), `level=ERROR msg="dependency log withheld" source=github.com/bsv-blockchain/go-overlay-services/pkg/core/engine`},
	} {
		out.Reset()
		fakeDependency(t, tc.h, tc.message, slog.String("outpoint", sentinel), slog.Any("error", errors.New(sentinel)))
		if got := strings.TrimSpace(out.String()); got != tc.want {
			t.Errorf("message %q logged %q, want %q", tc.message, got, tc.want)
		}
	}
}

func TestDependencyInheritedAttrs(t *testing.T) {
	var out bytes.Buffer
	h := Wrap(slog.NewTextHandler(&out, nil)).
		WithAttrs([]slog.Attr{slog.String("topic", sentinel)}).
		WithGroup(sentinel).
		WithAttrs([]slog.Attr{slog.Group(sentinel, slog.String("service", sentinel), slog.Any("err", context.Canceled))})
	fakeDependency(t, h, "unknown lookup service", slog.Int("size", 123), slog.String("mode", sentinel))
	const want = `level=ERROR msg="unknown lookup service" error_class=canceled`
	if got := strings.TrimSpace(out.String()); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestAnvilRecordGolden(t *testing.T) {
	var out bytes.Buffer
	logger := slog.New(Wrap(slog.NewTextHandler(&out, &slog.HandlerOptions{
		ReplaceAttr: func(_ []string, attr slog.Attr) slog.Attr {
			if attr.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return attr
		},
	}))).With("topic", "local").WithGroup("node").With("count", 3)
	logger.Error("node error", "error", errors.New("detail"))
	const want = "level=ERROR msg=\"node error\" topic=local node.count=3 node.error=detail\n"
	if got := out.String(); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
