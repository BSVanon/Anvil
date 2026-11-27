package spendwatch

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/txsource"
)

// warnLog is a slog handler keeping every warning it is given.
type warnLog struct {
	mu       sync.Mutex
	provider []string // each warning's provider attribute, in order
}

func (h *warnLog) Enabled(_ context.Context, l slog.Level) bool { return l >= slog.LevelWarn }
func (h *warnLog) WithAttrs([]slog.Attr) slog.Handler           { return h }
func (h *warnLog) WithGroup(string) slog.Handler                { return h }

func (h *warnLog) Handle(_ context.Context, r slog.Record) error {
	provider := ""
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "provider" {
			provider = a.Value.String()
		}
		return true
	})
	h.mu.Lock()
	h.provider = append(h.provider, provider)
	h.mu.Unlock()
	return nil
}

func (h *warnLog) warnings() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.provider...)
}

// TestUnverifiableClaimsAreCountedPerProviderAndWarnedSparingly: every
// claimed spend that does not verify is counted, in total and per
// provider, but each provider's is logged as a warning (naming that
// provider) at most once per unverifiableWarnEvery, so a hostile provider
// cannot flood the log.
func TestUnverifiableClaimsAreCountedPerProviderAndWarnedSparingly(t *testing.T) {
	forged := strings.Repeat("e", 64)
	stub := newProviderStub(t).set(txsource.BananaBlocks, answerSpentBy(forged)).set(txsource.WhatsOnChain, answerSpentBy(forged))
	log := &warnLog{}
	w := New(Config{
		RequestGap: time.Millisecond, Logger: slog.New(log),
		Verifier: ScriptVerifier(resolveTxSource{}), Providers: stub.providers(t, txsource.BananaBlocks, txsource.WhatsOnChain),
	})
	check := func(i int) {
		t.Helper()
		if spent, _, err := w.Check(context.Background(), fakeOutpoint(i)); spent || err == nil {
			t.Fatalf("check %d: spent=%v err=%v, want no usable answer", i, spent, err)
		}
	}
	for i := 0; i < 3; i++ {
		check(i)
	}
	if n := w.UnverifiableSpentClaims(); n != 6 {
		t.Fatalf("UnverifiableSpentClaims = %d, want 6 (two providers, three checks)", n)
	}
	counts := w.StatusCounters()
	for _, name := range []string{txsource.BananaBlocks, txsource.WhatsOnChain} {
		if n := counts["unverifiable_spent_claims_"+name]; n != 3 {
			t.Fatalf("unverifiable_spent_claims_%s = %d, want 3", name, n)
		}
	}
	if got := log.warnings(); len(got) != 2 || got[0] != txsource.BananaBlocks || got[1] != txsource.WhatsOnChain {
		t.Fatalf("warnings named %v, want one each for %s and %s", got, txsource.BananaBlocks, txsource.WhatsOnChain)
	}

	// Once a provider's minute has passed, its next one is logged again;
	// the other provider's minute has not, so it stays quiet.
	w.counters.warnMu.Lock()
	w.counters.lastWarn[txsource.BananaBlocks] = time.Now().Add(-2 * unverifiableWarnEvery)
	w.counters.warnMu.Unlock()
	check(3)
	if got := log.warnings(); len(got) != 3 || got[2] != txsource.BananaBlocks {
		t.Fatalf("warnings named %v, want a third for %s alone", got, txsource.BananaBlocks)
	}
}

// TestStatusCountersKeys: StatusCounters carries the two totals and one
// unverifiable count per provider the Watcher asks, the built-in
// WhatsOnChain client included when no Providers is configured.
func TestStatusCountersKeys(t *testing.T) {
	keys := func(m map[string]int64) []string {
		var out []string
		for k := range m {
			out = append(out, k)
		}
		return out
	}
	want := func(t *testing.T, m map[string]int64, names ...string) {
		t.Helper()
		expect := map[string]bool{"second_opinions_skipped": true, "unverifiable_spent_claims": true}
		for _, name := range names {
			expect["unverifiable_spent_claims_"+name] = true
		}
		if len(m) != len(expect) {
			t.Fatalf("keys %v, want %d keys", keys(m), len(expect))
		}
		for k, v := range m {
			if !expect[k] || v != 0 {
				t.Fatalf("unexpected key or non-zero count %s=%d in %v", k, v, keys(m))
			}
		}
	}
	stub := newProviderStub(t)
	want(t, New(Config{Providers: stub.providers(t, productionOrder...)}).StatusCounters(), productionOrder...)
	want(t, New(Config{}).StatusCounters(), txsource.WhatsOnChain)
}
