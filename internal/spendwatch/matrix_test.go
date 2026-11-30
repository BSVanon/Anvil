package spendwatch

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/txsource"
)

// spendClaimers are the providers whose replies can name a spender, so
// either can be the one making a claim: each is tried as the claimant,
// with the other configured after it answering "unspent".
var spendClaimers = [][2]string{
	{txsource.WhatsOnChain, txsource.BananaBlocks},
	{txsource.BananaBlocks, txsource.WhatsOnChain},
}

// TestCheckVerifiesEveryClaimOnTheProvidersPath runs the whole spendMatrix
// through Check on the Providers path, with each provider that can name a
// spend as the claimant: only the genuine spend is ever reported spent.
// Every hostile claim counts exactly like no answer from the claimant (it
// is counted as unverifiable, and the next provider is asked), so the
// result is the next provider's "unspent", never a spend.
func TestCheckVerifiesEveryClaimOnTheProvidersPath(t *testing.T) {
	for _, pair := range spendClaimers {
		claimer, other := pair[0], pair[1]
		for _, c := range spendMatrix() {
			t.Run(claimer+"/"+c.name, func(t *testing.T) {
				stub := newProviderStub(t).set(claimer, answerSpentBy(c.spender)).set(other, answerUnspent)
				w := New(Config{RequestGap: time.Millisecond, Verifier: ScriptVerifier(c.src), Providers: stub.providers(t, claimer, other)})

				spent, by, err := w.Check(context.Background(), c.outpoint)
				if c.genuine {
					if err != nil || !spent || by != c.spender {
						t.Fatalf("got spent=%v by=%q err=%v, want the genuine spend by %s", spent, by, err, c.spender)
					}
					if n := stub.count(other); n != 0 {
						t.Fatalf("a verified spend needs no second opinion: %s asked %d times", other, n)
					}
					if n := w.UnverifiableSpentClaims(); n != 0 {
						t.Fatalf("UnverifiableSpentClaims = %d for a genuine spend", n)
					}
					// Both claimants call the spend confirmed. Only
					// WhatsOnChain's word keeps it for good; a BananaBlocks
					// spend is kept for the unspent TTL alone.
					key, _, _, _ := normalize(c.outpoint)
					w.mu.Lock()
					expires := w.cache[key].expires
					w.mu.Unlock()
					if forGood := expires.IsZero(); forGood != (claimer == txsource.WhatsOnChain) {
						t.Fatalf("%s's verified spend cached for good=%v (expires %v)", claimer, forGood, expires)
					}
					return
				}
				if err != nil || spent || by != "" {
					t.Fatalf("got spent=%v by=%q err=%v, want the next provider's unspent and never a spend", spent, by, err)
				}
				if a, b := stub.count(claimer), stub.count(other); a != 1 || b != 1 {
					t.Fatalf("claimant asked %d times, next provider %d times; want 1 and 1", a, b)
				}
				if n := w.UnverifiableSpentClaims(); n != 1 {
					t.Fatalf("UnverifiableSpentClaims = %d, want 1", n)
				}
				if n := w.StatusCounters()["unverifiable_spent_claims_"+claimer]; n != 1 {
					t.Fatalf("unverifiable_spent_claims_%s = %d, want 1", claimer, n)
				}
			})
		}
	}
}

// TestDetailedResolveVerifiesEveryClaimOnTheProvidersPath runs the whole
// spendMatrix through the route's provider settlement, with each provider
// that can name a spend as the claimant: only the genuine spend is reported.
// Every hostile claim is counted and ignored as proof of a spend. One later
// unspent report is not enough to prove unspent, so the result is unknown.
// resolve caches nothing; the detailed path's cache lifetimes are pinned by
// TestDetailedCacheLifetimes, and provider-aware caching by the Check test above.
func TestDetailedResolveVerifiesEveryClaimOnTheProvidersPath(t *testing.T) {
	for _, pair := range spendClaimers {
		claimer, other := pair[0], pair[1]
		for _, c := range spendMatrix() {
			t.Run(claimer+"/"+c.name, func(t *testing.T) {
				stub := newProviderStub(t).set(claimer, answerSpentBy(c.spender)).set(other, answerUnspent)
				w := New(Config{RequestGap: time.Millisecond, Verifier: ScriptVerifier(c.src), Providers: stub.providers(t, claimer, other)})

				spent, by, err := resolveForDetailedCheck(context.Background(), w, c.outpoint)
				if c.genuine {
					if err != nil || !spent || by != c.spender {
						t.Fatalf("got spent=%v by=%q err=%v, want the genuine spend by %s", spent, by, err, c.spender)
					}
					if n := stub.count(other); n != 0 {
						t.Fatalf("a verified spend needs no second opinion: %s asked %d times", other, n)
					}
					if n := w.UnverifiableSpentClaims(); n != 0 {
						t.Fatalf("UnverifiableSpentClaims = %d for a genuine spend", n)
					}
					return
				}
				if !errors.Is(err, errProvidersDisagree) || spent || by != "" {
					t.Fatalf("got spent=%v by=%q err=%v, want provider disagreement and never a spend", spent, by, err)
				}
				if a, b := stub.count(claimer), stub.count(other); a != 1 || b != 1 {
					t.Fatalf("claimant asked %d times, next provider %d times; want 1 and 1", a, b)
				}
				if n := w.UnverifiableSpentClaims(); n != 1 {
					t.Fatalf("UnverifiableSpentClaims = %d, want 1", n)
				}
				if n := w.StatusCounters()["unverifiable_spent_claims_"+claimer]; n != 1 {
					t.Fatalf("unverifiable_spent_claims_%s = %d, want 1", claimer, n)
				}
			})
		}
	}
}

// TestPollVerifiesEveryClaimOnTheProvidersPath is the same matrix through
// the poll loop: the genuine spend is dispatched, and no hostile claim is
// ever dispatched, across two full polls of the outpoint, the first of
// which asked the claimant. (The second may be answered by whichever
// provider's pacing frees first, so the claimant is not always asked
// again.)
func TestPollVerifiesEveryClaimOnTheProvidersPath(t *testing.T) {
	for _, pair := range spendClaimers {
		claimer, other := pair[0], pair[1]
		for _, c := range spendMatrix() {
			t.Run(claimer+"/"+c.name, func(t *testing.T) {
				stub := newProviderStub(t).set(claimer, answerSpentBy(c.spender)).set(other, answerUnspent)
				w := New(Config{
					RequestGap: time.Millisecond, PollInterval: 10 * time.Millisecond,
					Verifier: ScriptVerifier(c.src), Providers: stub.providers(t, claimer, other),
				})
				var spends spendLog
				w.OnSpent("a", spends.add)
				if err := w.Watch(c.outpoint, "a"); err != nil {
					t.Fatal(err)
				}
				runWatcher(t, w)

				if c.genuine {
					waitFor(t, "the genuine spend to be dispatched", func() bool { return len(spends.all()) > 0 })
					if got, want := spends.all()[0], c.outpoint+">"+c.spender; got != want {
						t.Fatalf("dispatched %q, want %q", got, want)
					}
					return
				}
				// polls counts a poll before dispatching its spend, so two
				// polls means the first one has finished entirely.
				waitFor(t, "two polls", func() bool { polls, _ := w.Stats(); return polls >= 2 })
				if got := spends.all(); len(got) != 0 {
					t.Fatalf("a hostile claim was dispatched: %v", got)
				}
				if n := stub.count(claimer); n < 1 {
					t.Fatalf("the claimant was never asked")
				}
				if n := w.UnverifiableSpentClaims(); n < 1 {
					t.Fatalf("UnverifiableSpentClaims = %d, want the refused claim counted", n)
				}
			})
		}
	}
}
