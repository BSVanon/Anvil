package main

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/logquiet"
	"github.com/BSVanon/Anvil/internal/spv"
)

// valuePanicFetcher's quiet fetch panics with value.
type valuePanicFetcher struct{ value any }

func (f valuePanicFetcher) TxStatus(string) (*spv.TxStatusResult, error) { return nil, nil }
func (f valuePanicFetcher) FetchBEEF(string) ([]byte, string, error)     { return nil, "", nil }
func (f valuePanicFetcher) FetchBEEFQuiet(context.Context, string) ([]byte, string, error) {
	panic(f.value)
}

// TestTrackSourceQuietPanicNamesOnlyItsType: on a log-quiet context a fetch
// panic whose value carries a txid is logged, at any level, and returned
// with its type only.
func TestTrackSourceQuietPanicNamesOnlyItsType(t *testing.T) {
	carried := strings.Repeat("7e", 32)
	var logs syncBuffer
	src := &trackSource{
		fetcher: valuePanicFetcher{value: "upstream reply for " + carried},
		logger:  slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
	_, err := src.fetchBEEF(logquiet.With(context.Background()), strings.Repeat("d4", 32))
	if err == nil || strings.Contains(err.Error(), carried) || !strings.Contains(err.Error(), "string") {
		t.Fatalf("the quiet panic error = %v", err)
	}
	if out := logs.String(); !strings.Contains(out, "panicked") || !strings.Contains(out, "panic_type=string") ||
		strings.Contains(out, carried) {
		t.Fatalf("the quiet panic line must name only the panic's type:\n%s", out)
	}
}
