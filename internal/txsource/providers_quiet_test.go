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

// TestProviders_MismatchIsQuietForAQuietCaller: for a log-quiet caller
// (internal/logquiet) a provider's raw tx that does not hash to the txid is
// no warning, and spends no warning slot: the next unmarked caller's
// mismatch is warned.
func TestProviders_MismatchIsQuietForAQuietCaller(t *testing.T) {
	raw := []byte{0x05, 0x06, 0x07, 0x08}
	txid := realTxid(raw)
	var hitsFirst, hitsSecond []string
	firstURL := newStubServer(t, &hitsFirst, serveHex(hex.EncodeToString([]byte{0xff, 0xfe})), notFound)
	secondURL := newStubServer(t, &hitsSecond, serveHex(hex.EncodeToString(raw)), notFound)
	var logs bytes.Buffer
	// A burst of two, so the second fetch asks the first provider again.
	p, err := NewProvidersWithPolicies([]string{WhatsOnChain, BananaBlocks}, URLOverrides{
		WhatsOnChain: firstURL, BananaBlocks: secondURL,
	}, slog.New(slog.NewTextHandler(&logs, nil)), Policies{WhatsOnChain: {RatePerSec: 1, Burst: 2,
		RequestTimeout: time.Second, CooldownMin: time.Second, CooldownMax: 2 * time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	warnings := func() int { return strings.Count(logs.String(), "did not hash to the requested txid") }

	if got, _, err := p.FetchRawTx(logquiet.With(context.Background()), txid); err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("quiet fetch = %x, %v", got, err)
	}
	if warnings() != 0 || strings.Contains(logs.String(), txid) {
		t.Fatalf("a quiet caller's mismatch was logged at info or above:\n%s", logs.String())
	}
	if _, _, err := p.FetchRawTx(context.Background(), txid); err != nil {
		t.Fatal(err)
	}
	if warnings() != 1 || len(hitsFirst) != 2 {
		t.Fatalf("%d warnings for the unmarked caller, want 1 (first provider asked %d times):\n%s", warnings(), len(hitsFirst), logs.String())
	}
}
