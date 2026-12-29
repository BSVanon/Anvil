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
func (f valuePanicFetcher) FetchBEEF(string) ([]byte, string, error)     { panic(f.value) }
func (f valuePanicFetcher) FetchBEEFQuiet(context.Context, string) ([]byte, string, error) {
	panic(f.value)
}

func TestTrackingPanicErrorNamesOnlyItsType(t *testing.T) {
	txid := strings.Repeat("d4", 32)
	marker := "proof-panic-marker"
	var logs syncBuffer
	src := &trackSource{
		fetcher: valuePanicFetcher{value: marker + " " + txid},
		logger:  slog.New(slog.NewTextHandler(&logs, nil)),
	}
	got, err := src.fetchBEEF(t.Context(), txid)
	if got != nil || err == nil || err.Error() != "fetch BEEF panicked: string" {
		t.Fatalf("proof = %v, error = %v", got, err)
	}
	if out := logs.String(); strings.Contains(out, marker) || strings.Contains(out, txid) ||
		!strings.Contains(out, "panic_type=string") {
		t.Fatalf("expected type-only panic log, got:\n%s", out)
	}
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
