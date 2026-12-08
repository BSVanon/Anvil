package main

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/logquiet"
	"github.com/BSVanon/Anvil/internal/spv"
)

// quietFetcher counts its loud and quiet fetches and keeps the context each
// quiet fetch was given; quietPanics makes the quiet fetch panic.
type quietFetcher struct {
	mu          sync.Mutex
	loud, quiet int
	ctx         context.Context
	quietPanics bool
}

func (f *quietFetcher) TxStatus(string) (*spv.TxStatusResult, error) { return nil, nil }

func (f *quietFetcher) FetchBEEF(string) ([]byte, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loud++
	return []byte{0x01}, spv.BEEFSourceWoC, nil
}

func (f *quietFetcher) FetchBEEFQuiet(ctx context.Context, _ string) ([]byte, string, error) {
	f.mu.Lock()
	f.quiet++
	f.ctx = ctx
	panics := f.quietPanics
	f.mu.Unlock()
	if panics {
		panic("quiet fetch exploded")
	}
	return []byte{0x02}, spv.BEEFSourceWoC, nil
}

// TestTrackSourceFetchBEEFIsQuietForAQuietCaller is R-I: a log-quiet caller
// (internal/logquiet: a wallet reconcile check) is served by the fetcher's
// quiet fetch, under a context that keeps the mark and drops the caller's
// deadline; its panic line names no txid. Unmarked callers use FetchBEEF.
func TestTrackSourceFetchBEEFIsQuietForAQuietCaller(t *testing.T) {
	txid := strings.Repeat("d4", 32)
	var logs syncBuffer
	f := &quietFetcher{}
	src := &trackSource{fetcher: f, logger: slog.New(slog.NewTextHandler(&logs, nil))}
	ctx, cancel := context.WithTimeout(logquiet.With(context.Background()), time.Minute)
	defer cancel()

	if beef, err := src.fetchBEEF(ctx, txid); err != nil || len(beef) != 1 || beef[0] != 0x02 {
		t.Fatalf("quiet fetch = %x, %v", beef, err)
	}
	if f.quiet != 1 || f.loud != 0 || !logquiet.Quiet(f.ctx) {
		t.Fatalf("loud=%d quiet=%d; the quiet fetch must serve a marked caller under a marked context", f.loud, f.quiet)
	}
	if _, ok := f.ctx.Deadline(); ok {
		t.Fatal("the quiet fetch inherited the caller's deadline")
	}
	if beef, err := src.fetchBEEF(context.Background(), txid); err != nil || beef[0] != 0x01 || f.loud != 1 {
		t.Fatalf("unmarked fetch = %x, %v, loud=%d", beef, err, f.loud)
	}

	f.quietPanics = true
	if _, err := src.fetchBEEF(ctx, txid); err == nil {
		t.Fatal("a panicking quiet fetch must be an error")
	}
	if !strings.Contains(logs.String(), "panicked") || strings.Contains(logs.String(), txid) {
		t.Fatalf("the quiet panic line must be logged without the txid:\n%s", logs.String())
	}
}
