package spendwatch

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BSVanon/Anvil/internal/errclass"
	"github.com/BSVanon/Anvil/internal/logquiet"
	"github.com/BSVanon/Anvil/internal/txsource"
)

// unverifiableWarnEvery bounds how often a provider's unverifiable claimed
// spend is logged as a warning, per provider, so a hostile provider cannot
// flood the log.
const unverifiableWarnEvery = time.Minute

// counters are a Watcher's resolve counts beyond Stats.
type counters struct {
	secondOpinionSkipped atomic.Int64
	unverifiable         atomic.Int64
	byProvider           map[string]*atomic.Int64 // fixed at New, so read without a lock

	warnMu   sync.Mutex
	lastWarn map[string]time.Time // one entry per provider at most
}

func newCounters(names []string) *counters {
	c := &counters{byProvider: make(map[string]*atomic.Int64, len(names)), lastWarn: make(map[string]time.Time)}
	for _, name := range names {
		c.byProvider[name] = new(atomic.Int64)
	}
	return c
}

// SecondOpinionsSkipped counts the times an unspent answer's second
// opinion (see resolve) was refused by that provider's gate right now: its
// pacing, a cool-down after a 429, or a daily cap. Nothing else is
// counted: not a provider that answered with nothing usable, nor a second
// opinion skipped because the lookup's ctx had too little time left. It is
// separate from Stats so that method's two-value signature, which
// internal/ordtrack destructures, does not change.
func (w *Watcher) SecondOpinionsSkipped() int64 {
	return w.counters.secondOpinionSkipped.Load()
}

// UnverifiableSpentClaims counts the providers' "spent" claims that failed
// verification for a reason other than the lookup's ctx ending.
func (w *Watcher) UnverifiableSpentClaims() int64 {
	return w.counters.unverifiable.Load()
}

// StatusCounters returns this Watcher's counters for /status:
// second_opinions_skipped, unverifiable_spent_claims, and
// unverifiable_spent_claims_<provider> for each provider it asks.
func (w *Watcher) StatusCounters() map[string]int64 {
	out := map[string]int64{
		"second_opinions_skipped":   w.counters.secondOpinionSkipped.Load(),
		"unverifiable_spent_claims": w.counters.unverifiable.Load(),
	}
	for name, n := range w.counters.byProvider {
		out["unverifiable_spent_claims_"+name] = n.Load()
	}
	return out
}

// noteUnverifiable counts provider's claimed spend that did not verify and
// logs a warning naming the provider, at most once per provider per
// unverifiableWarnEvery. For a log-quiet ctx (internal/logquiet) the line
// is logged at debug and spends no warning slot.
func (w *Watcher) noteUnverifiable(ctx context.Context, provider string, err error) {
	c := w.counters
	c.unverifiable.Add(1)
	if n := c.byProvider[provider]; n != nil {
		n.Add(1)
	}
	if logquiet.Quiet(ctx) {
		w.logger.DebugContext(ctx, "spend watch: a provider's claimed spend did not verify, so it counts as no answer from that provider",
			"provider", txsource.ProviderLabel(provider), "error_class", errclass.ErrorClass(err), "panic", verificationPanicText(err))
		return
	}
	now := time.Now()
	c.warnMu.Lock()
	last, seen := c.lastWarn[provider]
	warn := !seen || now.Sub(last) >= unverifiableWarnEvery
	if warn {
		c.lastWarn[provider] = now
	}
	c.warnMu.Unlock()
	if warn {
		w.logger.Warn("spend watch: a provider's claimed spend did not verify, so it counts as no answer from that provider",
			"provider", txsource.ProviderLabel(provider), "error_class", errclass.ErrorClass(err), "panic", verificationPanicText(err))
	}
}

// verificationPanicText is the type-only text of a recovered verifier panic
// (verifier.go builds it from "%T"), or "" for any other failure, so the
// report keeps the panic type without a spend identifier.
func verificationPanicText(err error) string {
	var panicked verificationPanic
	if errors.As(err, &panicked) {
		return string(panicked)
	}
	return ""
}
