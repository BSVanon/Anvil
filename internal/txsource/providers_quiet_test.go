package txsource

import (
	"bytes"
	"context"
	"encoding/hex"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/logquiet"
)

type mismatchLogCapture struct {
	slog.Handler
	debugContext context.Context
	infoOrAbove  int
}

func (h *mismatchLogCapture) Handle(ctx context.Context, r slog.Record) error {
	if strings.Contains(r.Message, "did not hash to the requested txid") {
		if r.Level == slog.LevelDebug {
			h.debugContext = ctx
		}
		if r.Level >= slog.LevelInfo {
			h.infoOrAbove++
		}
	}
	return h.Handler.Handle(ctx, r)
}

// TestProviders_MismatchIsQuietForAQuietCaller: for a log-quiet caller
// (internal/logquiet) a provider's raw tx that does not hash to the txid is
// logged at debug without the request context. It spends no warning slot:
// the next unmarked caller's mismatch is warned.
func TestProviders_MismatchIsQuietForAQuietCaller(t *testing.T) {
	raw := []byte{0x05, 0x06, 0x07, 0x08}
	txid := realTxid(raw)
	var hitsFirst, hitsSecond []string
	firstURL := newStubServer(t, &hitsFirst, serveHex(hex.EncodeToString([]byte{0xff, 0xfe})), notFound)
	secondURL := newStubServer(t, &hitsSecond, serveHex(hex.EncodeToString(raw)), notFound)
	var logs bytes.Buffer
	capture := &mismatchLogCapture{Handler: slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})}
	// A burst of two, so the second fetch asks the first provider again.
	p, err := NewProvidersWithPolicies([]string{WhatsOnChain, BananaBlocks}, URLOverrides{
		WhatsOnChain: firstURL, BananaBlocks: secondURL,
	}, slog.New(capture), Policies{WhatsOnChain: {RatePerSec: 1, Burst: 2,
		RequestTimeout: time.Second, CooldownMin: time.Second, CooldownMax: 2 * time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	if got, _, err := p.FetchRawTx(logquiet.With(context.Background()), txid); err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("quiet fetch = %x, %v", got, err)
	}
	if capture.infoOrAbove != 0 || strings.Contains(logs.String(), txid) {
		t.Fatalf("a quiet caller's mismatch was logged at info or above:\n%s", logs.String())
	}
	if capture.debugContext == nil || logquiet.Quiet(capture.debugContext) {
		t.Fatalf("want a mismatch debug record without the quiet caller's context:\n%s", logs.String())
	}
	if _, _, err := p.FetchRawTx(context.Background(), txid); err != nil {
		t.Fatal(err)
	}
	if capture.infoOrAbove != 1 || len(hitsFirst) != 2 {
		t.Fatalf("%d warnings for the unmarked caller, want 1 (first provider asked %d times):\n%s", capture.infoOrAbove, len(hitsFirst), logs.String())
	}
}
