package spendwatch

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/txsource"
)

// TestCheckWalkUsesAllRemainingContext proves Check requires its second
// unspent answer and lets the caller deadline bound that exhaustive walk.
func TestCheckWalkUsesAllRemainingContext(t *testing.T) {
	stub := newProviderStub(t).set(txsource.Bitails, answerUnspent).
		set(txsource.BananaBlocks, answerUnspent).delay(txsource.BananaBlocks, 3*time.Second)
	w := New(Config{RequestGap: time.Millisecond, Verifier: alwaysVerified, Providers: stub.providers(t, txsource.Bitails, txsource.BananaBlocks)})
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	spent, _, err := w.Check(ctx, fakeOutpoint(1))
	if !errors.Is(err, context.DeadlineExceeded) || spent {
		t.Fatalf("spent=%v err=%v, want the mandatory confirmation bounded by ctx", spent, err)
	}
	if took := time.Since(start); took > 500*time.Millisecond {
		t.Fatalf("returned %v after a 200ms deadline", took)
	}
	if n := stub.count(txsource.BananaBlocks); n != 1 {
		t.Fatalf("mandatory confirmation was asked %d times, want 1", n)
	}
}

// TestCheckWalkHasNoLegacySubdeadline proves Check uses the same exhaustive
// provider walk as CheckDetailed, bounded only by its caller deadline.
func TestCheckWalkHasNoLegacySubdeadline(t *testing.T) {
	stub := newProviderStub(t).set(txsource.Bitails, answerUnspent).
		set(txsource.BananaBlocks, answerUnspent).delay(txsource.BananaBlocks, 300*time.Millisecond)
	w := New(Config{RequestGap: time.Millisecond, Verifier: alwaysVerified, Providers: stub.providers(t, txsource.Bitails, txsource.BananaBlocks)})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	spent, _, err := w.Check(ctx, fakeOutpoint(2))
	if err != nil || spent {
		t.Fatalf("spent=%v err=%v, want the delayed provider's unspent confirmation", spent, err)
	}
	if took := time.Since(start); took < 250*time.Millisecond || took > time.Second {
		t.Fatalf("returned after %v, want the provider's roughly 300ms response time", took)
	}
	if n := stub.count(txsource.BananaBlocks); n != 1 {
		t.Fatalf("the second opinion was asked %d times, want 1", n)
	}
	if n := w.SecondOpinionsSkipped(); n != 0 {
		t.Fatalf("SecondOpinionsSkipped = %d; a second opinion that was asked is not skipped", n)
	}
}

// TestDetailedSecondOpinionUsesAllRemainingContext: a short parent deadline
// still attempts the route's mandatory confirmation and returns its timeout.
func TestDetailedSecondOpinionUsesAllRemainingContext(t *testing.T) {
	stub := newProviderStub(t).set(txsource.Bitails, answerUnspent).
		set(txsource.BananaBlocks, answerUnspent).delay(txsource.BananaBlocks, 3*time.Second)
	w := New(Config{RequestGap: time.Millisecond, Verifier: alwaysVerified, Providers: stub.providers(t, txsource.Bitails, txsource.BananaBlocks)})
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	spent, _, err := resolveForDetailedCheck(ctx, w, fakeOutpoint(1))
	if !errors.Is(err, context.DeadlineExceeded) || spent {
		t.Fatalf("spent=%v err=%v, want the mandatory confirmation bounded by ctx", spent, err)
	}
	if took := time.Since(start); took > 500*time.Millisecond {
		t.Fatalf("returned %v after a 200ms deadline", took)
	}
	if n := stub.count(txsource.BananaBlocks); n != 1 {
		t.Fatalf("mandatory confirmation was asked %d times, want 1", n)
	}
}

// TestDetailedWalkUsesParentDeadline proves the public route's provider walk
// is bounded only by its parent deadline.
func TestDetailedWalkUsesParentDeadline(t *testing.T) {
	stub := newProviderStub(t).set(txsource.Bitails, answerUnspent).
		set(txsource.BananaBlocks, answerUnspent).delay(txsource.BananaBlocks, 3*time.Second)
	w := New(Config{RequestGap: time.Millisecond, Verifier: alwaysVerified, Providers: stub.providers(t, txsource.Bitails, txsource.BananaBlocks)})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := time.Now()
	spent, _, err := resolveForDetailedCheck(ctx, w, fakeOutpoint(2))
	if err != nil || spent {
		t.Fatalf("spent=%v err=%v, want the delayed provider's unspent confirmation", spent, err)
	}
	if took := time.Since(start); took < 2500*time.Millisecond || took > 5*time.Second {
		t.Fatalf("returned after %v, want the provider's roughly 3s response time", took)
	}
	if n := stub.count(txsource.BananaBlocks); n != 1 {
		t.Fatalf("the second opinion was asked %d times, want 1", n)
	}
	if n := w.SecondOpinionsSkipped(); n != 0 {
		t.Fatalf("SecondOpinionsSkipped = %d; a second opinion that was asked is not skipped", n)
	}
}

// TestCtxEndingDuringTheSecondOpinionIsCtxsError: the lookup's own ctx
// ending while its second opinion is outstanding gives ctx's error, not
// the first answer, and nothing is cached.
func TestCtxEndingDuringTheSecondOpinionIsCtxsError(t *testing.T) {
	stub := newProviderStub(t).set(txsource.Bitails, answerUnspent).
		set(txsource.BananaBlocks, answerUnspent).delay(txsource.BananaBlocks, 3*time.Second)
	w := New(Config{RequestGap: time.Millisecond, Verifier: alwaysVerified, Providers: stub.providers(t, txsource.Bitails, txsource.BananaBlocks)})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { // cancel once the second opinion is outstanding
		for deadline := time.Now().Add(2 * time.Second); stub.count(txsource.BananaBlocks) == 0 && time.Now().Before(deadline); {
			time.Sleep(time.Millisecond)
		}
		cancel()
	}()
	if _, _, err := w.Check(ctx, fakeOutpoint(3)); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want ctx's error", err)
	}
	if n := stub.count(txsource.BananaBlocks); n != 1 {
		t.Fatalf("the second opinion was asked %d times, want 1", n)
	}
	if n := w.cacheLen(); n != 0 {
		t.Fatalf("%d answers cached after ctx ended", n)
	}
}

// TestCtxEndingDuringVerificationIsCtxsError: a ctx that has already ended,
// or ends while a claimed spend is being verified (whether or not the
// Verifier's transaction source honours ctx), gives ctx's error promptly:
// never the next provider's "unspent", never an unverifiable claim, and
// never a cached answer. The next Check looks the outpoint up again.
func TestCtxEndingDuringVerificationIsCtxsError(t *testing.T) {
	source, spend, src := genuineSpend()
	outpoint := source.TxID().String() + "_0"
	newStub := func(t *testing.T) *providerStub {
		return newProviderStub(t).set(txsource.WhatsOnChain, answerSpentBy(spend.TxID().String())).set(txsource.BananaBlocks, answerUnspent)
	}

	t.Run("already ended", func(t *testing.T) {
		stub := newStub(t)
		w := New(Config{RequestGap: time.Millisecond, Verifier: ScriptVerifier(src), Providers: stub.providers(t, txsource.WhatsOnChain, txsource.BananaBlocks)})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, _, err := w.Check(ctx, outpoint); !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want ctx's error", err)
		}
		if a, b := stub.count(txsource.WhatsOnChain), stub.count(txsource.BananaBlocks); a+b != 0 || w.cacheLen() != 0 {
			t.Fatalf("an ended ctx asked %d+%d providers and cached %d answers", a, b, w.cacheLen())
		}
	})

	for _, honour := range []bool{true, false} {
		name := "source ignores ctx"
		if honour {
			name = "source honours ctx"
		}
		t.Run(name, func(t *testing.T) {
			stub := newStub(t)
			hang := newSwitchSource(t, src, honour)
			hang.hanging.Store(true)
			w := New(Config{RequestGap: time.Millisecond, Verifier: ScriptVerifier(hang), Providers: stub.providers(t, txsource.WhatsOnChain, txsource.BananaBlocks)})

			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			start := time.Now()
			if _, _, err := w.Check(ctx, outpoint); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("got %v, want ctx's deadline error", err)
			}
			if took := time.Since(start); took > time.Second {
				t.Fatalf("returned %v after a 100ms deadline", took)
			}
			if n := stub.count(txsource.BananaBlocks); n != 0 {
				t.Fatalf("the next provider was asked %d times after ctx ended", n)
			}
			if n := w.UnverifiableSpentClaims(); n != 0 {
				t.Fatalf("UnverifiableSpentClaims = %d; a ctx ending is not an unverifiable claim", n)
			}
			if n := w.cacheLen(); n != 0 {
				t.Fatalf("%d answers cached after ctx ended", n)
			}

			hang.hanging.Store(false)
			time.Sleep(400 * time.Millisecond) // WhatsOnChain's gate frees
			got, by, err := w.Check(context.Background(), outpoint)
			if err != nil || !got || by != spend.TxID().String() {
				t.Fatalf("next check: spent=%v by=%q err=%v, want the verified spend", got, by, err)
			}
			if n := stub.count(txsource.WhatsOnChain); n != 2 {
				t.Fatalf("WhatsOnChain asked %d times, want 2: the next check must look the outpoint up again", n)
			}
		})
	}
}

// TestVerifierPanicFailsTheClaim: a Verifier that panics fails that claim,
// like any other unverifiable one, without taking the lookup down.
func TestVerifierPanicFailsTheClaim(t *testing.T) {
	stub := newProviderStub(t).set(txsource.BananaBlocks, answerSpentBy(txC))
	w := New(Config{
		RequestGap: time.Millisecond, Providers: stub.providers(t, txsource.BananaBlocks),
		Verifier: func(context.Context, string, string) (int, error) { panic("verifier bug") },
	})
	spent, _, err := w.Check(context.Background(), fakeOutpoint(4))
	if spent || !errors.Is(err, errNoUsableAnswer) {
		t.Fatalf("spent=%v err=%v, want no usable answer", spent, err)
	}
	if n := w.UnverifiableSpentClaims(); n != 1 {
		t.Fatalf("UnverifiableSpentClaims = %d, want 1", n)
	}
}

func TestCheckAddsDeadlineWhenCallerHasNone(t *testing.T) {
	stub := newProviderStub(t).set(txsource.BananaBlocks, answerSpentBy(txC))
	var remaining time.Duration
	w := New(Config{
		RequestGap: time.Millisecond, Providers: stub.providers(t, txsource.BananaBlocks),
		Verifier: func(ctx context.Context, _, _ string) (int, error) {
			deadline, ok := ctx.Deadline()
			if !ok {
				return -1, errors.New("verification context has no deadline")
			}
			remaining = time.Until(deadline)
			return 0, nil
		},
	})

	spent, _, err := w.Check(context.Background(), fakeOutpoint(5))
	if err != nil || !spent {
		t.Fatalf("spent=%v err=%v, want a verified spend", spent, err)
	}
	if remaining <= 0 || remaining > checkWithoutDeadlineTimeout {
		t.Fatalf("verification deadline remaining=%v, want within %v", remaining, checkWithoutDeadlineTimeout)
	}
}
