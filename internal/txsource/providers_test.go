package txsource

import (
	"context"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fixtureTxid is the mined mainnet coinbase transaction the testdata/
// fixtures in this directory were captured from (WhatsOnChain block
// 977000, 236 confirmations at capture time) — see the comment on
// TestProviders_LiveFixtureParsers for how they were taken.
const fixtureTxid = "38185da73a917497ade22ddb05f993de49f26a13d9dcef42e2bef1e7bbcd0d3c"

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// newStubServer serves one provider's /hex and /proof(/tsc) endpoints from
// hexFn/proofFn (chosen by whether the path contains "proof"), recording
// every path hit into *hits. All calls in these tests are sequential
// (FetchRawTx/FetchProof try providers one at a time), so *hits needs no
// locking.
func newStubServer(t *testing.T, hits *[]string, hexFn, proofFn http.HandlerFunc) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		*hits = append(*hits, r.URL.Path)
		switch {
		case strings.Contains(r.URL.Path, "proof"):
			proofFn(w, r)
		default:
			hexFn(w, r)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL
}

func notFound(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNotFound) }

func serveHex(hexBody string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte(hexBody))
	}
}

func serveJSON(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}
}

// TestProviders_OrderIsHonoured: three stub providers each answering
// correctly must be tried in the configured order, first to last, and
// FetchRawTx must stop at (and report) the first one.
func TestProviders_OrderIsHonoured(t *testing.T) {
	raw := []byte{0xde, 0xad, 0xbe, 0xef}
	txid := realTxid(raw)
	rawHex := hex.EncodeToString(raw)

	var hitsWoC, hitsBB, hitsBT []string
	wocURL := newStubServer(t, &hitsWoC, serveHex(rawHex), notFound)
	bbURL := newStubServer(t, &hitsBB, serveHex(rawHex), notFound)
	btURL := newStubServer(t, &hitsBT, serveHex(rawHex), notFound)

	p, err := NewProviders([]string{WhatsOnChain, BananaBlocks, Bitails}, URLOverrides{
		WhatsOnChain: wocURL, BananaBlocks: bbURL, Bitails: btURL,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, source, err := p.FetchRawTx(context.Background(), txid)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if source != WhatsOnChain {
		t.Fatalf("got source %q, want %q (first in order)", source, WhatsOnChain)
	}
	if hex.EncodeToString(got) != rawHex {
		t.Fatalf("got %x, want %x", got, raw)
	}
	if len(hitsBB) != 0 || len(hitsBT) != 0 {
		t.Fatalf("expected the first provider to satisfy the request; bananablocks hits=%v bitails hits=%v", hitsBB, hitsBT)
	}
}

// TestProviders_FallbackOnErrorAnd404AndMismatch covers three distinct
// reasons the first provider in order can fail, each falling through to
// the second.
func TestProviders_FallbackOnErrorAnd404AndMismatch(t *testing.T) {
	raw := []byte{0x01, 0x02, 0x03, 0x04}
	txid := realTxid(raw)
	rawHex := hex.EncodeToString(raw)
	wrongHex := hex.EncodeToString([]byte{0xff, 0xff, 0xff, 0xff})

	cases := []struct {
		name      string
		firstFn   http.HandlerFunc
		wantFirst bool
	}{
		{"404", notFound, false},
		{"5xx", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusInternalServerError) }, false},
		{"mismatch", serveHex(wrongHex), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var hitsFirst, hitsSecond []string
			firstURL := newStubServer(t, &hitsFirst, c.firstFn, notFound)
			secondURL := newStubServer(t, &hitsSecond, serveHex(rawHex), notFound)

			p, err := NewProviders([]string{WhatsOnChain, BananaBlocks}, URLOverrides{
				WhatsOnChain: firstURL, BananaBlocks: secondURL,
			}, nil)
			if err != nil {
				t.Fatal(err)
			}
			got, source, err := p.FetchRawTx(context.Background(), txid)
			if err != nil {
				t.Fatalf("expected fallback to succeed, got error: %v", err)
			}
			if source != BananaBlocks {
				t.Fatalf("got source %q, want fallback %q", source, BananaBlocks)
			}
			if hex.EncodeToString(got) != rawHex {
				t.Fatalf("got %x, want %x", got, raw)
			}
		})
	}
}

// TestProviders_429SkipsForRetryAfter: a 429 with a Retry-After header
// must make FetchRawTx skip straight to the next provider on this call,
// AND must keep skipping that provider (rather than retrying immediately)
// until the cool-down elapses.
func TestProviders_429SkipsForRetryAfter(t *testing.T) {
	raw := []byte{0x09, 0x08, 0x07}
	txid := realTxid(raw)
	rawHex := hex.EncodeToString(raw)

	var hitsFirst, hitsSecond []string
	firstURL := newStubServer(t, &hitsFirst, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "3600") // long enough that a flaky re-check inside the test can't race it
		w.WriteHeader(http.StatusTooManyRequests)
	}, notFound)
	secondURL := newStubServer(t, &hitsSecond, serveHex(rawHex), notFound)

	p, err := NewProviders([]string{WhatsOnChain, BananaBlocks}, URLOverrides{
		WhatsOnChain: firstURL, BananaBlocks: secondURL,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Both providers' own steady-state rate gaps are irrelevant to what
	// this test checks (the 429 cool-down specifically) and would
	// otherwise make the second back-to-back call skip the fallback
	// provider too, for an unrelated reason. Zero them out.
	p.clients[0].gate.gap, p.clients[1].gate.gap = 0, 0

	// First call: hits the 429, falls through.
	if _, source, err := p.FetchRawTx(context.Background(), txid); err != nil || source != BananaBlocks {
		t.Fatalf("got source=%q err=%v, want fallback to bananablocks", source, err)
	}
	if len(hitsFirst) != 1 {
		t.Fatalf("expected exactly one hit on the rate-limited provider, got %d", len(hitsFirst))
	}

	// Second call, immediately after: the 429 cool-down must still be in
	// effect, so the first provider must not be hit again.
	if _, source, err := p.FetchRawTx(context.Background(), txid); err != nil || source != BananaBlocks {
		t.Fatalf("got source=%q err=%v, want fallback to bananablocks again", source, err)
	}
	if len(hitsFirst) != 1 {
		t.Fatalf("expected the cooling-down provider to stay skipped, got %d hits", len(hitsFirst))
	}
}

// TestProviders_BitailsDailyCap: once Bitails' configured daily count is
// spent, further calls must skip it without another HTTP request, until
// (per the gate's own UTC-date key) the next day.
func TestProviders_BitailsDailyCap(t *testing.T) {
	raw := []byte{0x0a, 0x0b}
	txid := realTxid(raw)
	rawHex := hex.EncodeToString(raw)

	var hits []string
	btURL := newStubServer(t, &hits, serveHex(rawHex), notFound)

	p, err := NewProviders([]string{Bitails}, URLOverrides{Bitails: btURL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	g := p.clients[0].gate
	g.gap = 0 // isolate the daily cap from the per-second pacing in this test

	// Spend the daily budget directly on the gate rather than looping
	// 1,000 real HTTP round trips.
	g.dailyCap = 2
	if !g.allow() || !g.allow() {
		t.Fatal("expected the first two calls within the cap to be allowed")
	}
	if g.allow() {
		t.Fatal("expected the third call to be refused once the daily cap is spent")
	}

	// FetchRawTx must see the same refusal and report a miss rather than
	// making an HTTP request.
	if _, _, err := p.FetchRawTx(context.Background(), txid); !errors.Is(err, ErrMiss) {
		t.Fatalf("expected ErrMiss once the daily cap is spent, got %v", err)
	}
	if len(hits) != 0 {
		t.Fatalf("expected no HTTP request once the daily cap is spent, got %d", len(hits))
	}
}

// TestProviders_ConfigValidation covers NewProviders' own input checks —
// the same rules internal/config/providers.go enforces at config load,
// re-checked here for any caller that builds a Providers directly.
func TestProviders_ConfigValidation(t *testing.T) {
	if _, err := NewProviders(nil, URLOverrides{}, nil); err == nil {
		t.Error("expected an error for an empty order")
	}
	if _, err := NewProviders([]string{"not-a-real-provider"}, URLOverrides{}, nil); err == nil {
		t.Error("expected an error for an unknown provider name")
	}
	if _, err := NewProviders([]string{WhatsOnChain, WhatsOnChain}, URLOverrides{}, nil); err == nil {
		t.Error("expected an error for a duplicate provider name")
	}
	if _, err := NewProviders(DefaultOrder, URLOverrides{}, nil); err != nil {
		t.Errorf("DefaultOrder must be valid, got %v", err)
	}
}

// TestProviders_LiveFixtureParsers runs each provider's proof/hex parser
// against the real response its live API gave for a mined mainnet
// coinbase tx (WhatsOnChain block 977000, height 977000, 236
// confirmations at capture time — chosen deep enough that a reorg
// invalidating it during development was not a practical concern),
// captured 2026-11-26 and saved under testdata/. This is the "each
// provider's parser, run on its saved live fixtures" acceptance test —
// no network access, but the bytes are exactly what each provider's real
// HTTP endpoint returned, confirmed by hand before writing the parser
// (see internal/txsource's package doc and providers.go's endpoint
// comments for the endpoints exercised).
func TestProviders_LiveFixtureParsers(t *testing.T) {
	for _, name := range []string{WhatsOnChain, BananaBlocks, Bitails} {
		t.Run(name, func(t *testing.T) {
			hexFixture := readFixture(t, name+"_hex.txt")
			proofFixture := readFixture(t, name+"_proof.json")

			var hits []string
			base := newStubServer(t, &hits, serveHex(string(hexFixture)), serveJSON(string(proofFixture)))

			p, err := NewProviders([]string{name}, overridesFor(name, base), nil)
			if err != nil {
				t.Fatal(err)
			}
			// This test calls both endpoints back-to-back to check parsing,
			// not pacing (that's gate_test's / TestGate_PacesSteadyState's
			// job) — both calls go through this provider's one shared gate
			// (raw and proof requests count against the same per-provider
			// budget), so the second call would otherwise be skipped.
			p.clients[0].gate.gap = 0

			raw, source, err := p.FetchRawTx(context.Background(), fixtureTxid)
			if err != nil {
				t.Fatalf("FetchRawTx: %v", err)
			}
			if source != name {
				t.Fatalf("got source %q, want %q", source, name)
			}
			if hex.EncodeToString(raw) != strings.TrimSpace(string(hexFixture)) {
				t.Fatalf("raw bytes did not round-trip the fixture hex")
			}

			proof, err := p.FetchProof(context.Background(), fixtureTxid)
			if err != nil {
				t.Fatalf("FetchProof: %v", err)
			}
			if len(proof.Nodes) == 0 {
				t.Fatal("expected a non-empty node list")
			}
			if proof.Source != name {
				t.Fatalf("got proof source %q, want %q", proof.Source, name)
			}
			// BananaBlocks is the one provider whose target is explicitly a
			// merkle root, not a block hash — every other provider's proof
			// target is a block hash. This is the entire reason
			// Proof.TargetIsHash exists: a height can be resolved from a
			// block-hash target via this node's own header store, but never
			// from a merkle-root target.
			wantHashTarget := name != BananaBlocks
			if proof.TargetIsHash != wantHashTarget {
				t.Fatalf("got TargetIsHash=%v, want %v for %s", proof.TargetIsHash, wantHashTarget, name)
			}
		})
	}
}

func overridesFor(name, base string) URLOverrides {
	switch name {
	case WhatsOnChain:
		return URLOverrides{WhatsOnChain: base}
	case BananaBlocks:
		return URLOverrides{BananaBlocks: base}
	case Bitails:
		return URLOverrides{Bitails: base}
	default:
		return URLOverrides{}
	}
}

// TestGate_PacesSteadyState: back-to-back calls faster than the
// configured gap must not all be allowed — proving providers are paced
// client-side rather than only reactively, after a 429.
func TestGate_PacesSteadyState(t *testing.T) {
	g := newGate(50*time.Millisecond, 0)
	if !g.allow() {
		t.Fatal("first call should be allowed")
	}
	if g.allow() {
		t.Fatal("an immediate second call within the gap must be refused")
	}
	time.Sleep(60 * time.Millisecond)
	if !g.allow() {
		t.Fatal("a call after the gap has elapsed should be allowed")
	}
}
