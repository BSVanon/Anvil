package spendwatch

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// alwaysVerified is a stub Verifier for tests (in watch_test.go) whose
// focus is caching or poll-dispatch mechanics, not verification semantics.
func alwaysVerified(context.Context, string, string) (int, error) { return 0, nil }

// resolveForDetailedCheck exercises the provider-settlement mode used after
// CheckDetailed has verified the source output. It keeps the route's mandatory
// agreement tests separate from Check's legacy certgate/poll contract.
func resolveForDetailedCheck(ctx context.Context, w *Watcher, outpoint string) (bool, string, error) {
	key, txid, vout, ok := normalize(outpoint)
	if !ok {
		return false, "", errors.New("invalid test outpoint")
	}
	ans, err := w.resolve(ctx, key, txid, vout, true)
	return ans.spent, ans.txid, err
}

// resolveTxSource is a minimal TransactionSource over a fixed map.
type resolveTxSource struct {
	txs map[string]*transaction.Transaction
}

func (s resolveTxSource) Tx(_ context.Context, txid string) (*transaction.Transaction, error) {
	if tx, ok := s.txs[txid]; ok {
		return tx, nil
	}
	return nil, errors.New("not found")
}

// genuineSpend returns an OP_TRUE-locked source output and a transaction
// that genuinely spends it — the simplest script-valid pair — plus a
// TransactionSource serving both, for proving resolve (providers.go) only
// ever reports a spend that actually verifies.
func genuineSpend() (sourceTx, spendTx *transaction.Transaction, src resolveTxSource) {
	sourceTx, spendTx = spendPair(0, script.Script{script.OpTRUE}, script.Script{})
	txs := map[string]*transaction.Transaction{
		sourceTx.TxID().String(): sourceTx, spendTx.TxID().String(): spendTx,
	}
	return sourceTx, spendTx, resolveTxSource{txs: txs}
}

// wocSpentServer serves the built-in WhatsOnChain-shaped reply resolve's
// fallback path (no Providers configured) parses: a 404 when spender is
// empty, else a 200 naming spender with status.
func wocSpentServer(t *testing.T, spender, status string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if spender == "" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("Not Found"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"txid":"` + spender + `","vin":0,"status":"` + status + `"}`))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestResolveRequiresVerificationBeforeCheckReportsSpent(t *testing.T) {
	source, spend, src := genuineSpend()
	outpoint := source.TxID().String() + "_0"

	t.Run("hostile claim is refused, never reported spent", func(t *testing.T) {
		url := wocSpentServer(t, strings.Repeat("a", 64), "confirmed")
		w := New(Config{WoCBase: url, RequestGap: time.Microsecond, Verifier: ScriptVerifier(src)})
		spent, _, err := w.Check(context.Background(), outpoint)
		if err == nil || spent {
			t.Fatalf("got spent=%v err=%v, want an error and never spent=true", spent, err)
		}
	})

	t.Run("genuine spend verifies", func(t *testing.T) {
		url := wocSpentServer(t, spend.TxID().String(), "confirmed")
		w := New(Config{WoCBase: url, RequestGap: time.Microsecond, Verifier: ScriptVerifier(src)})
		got, by, err := w.Check(context.Background(), outpoint)
		if err != nil || !got || by != spend.TxID().String() {
			t.Fatalf("got spent=%v by=%q err=%v, want the genuine spend verified", got, by, err)
		}
	})
}

func TestResolveRequiresVerificationForThePollLoop(t *testing.T) {
	source, spend, src := genuineSpend()
	outpoint := source.TxID().String() + "_0"

	t.Run("hostile claim is never dispatched", func(t *testing.T) {
		url := wocSpentServer(t, strings.Repeat("a", 64), "confirmed")
		w := New(Config{WoCBase: url, RequestGap: time.Millisecond, PollInterval: 10 * time.Millisecond, Verifier: ScriptVerifier(src)})
		var spends spendLog
		w.OnSpent("a", spends.add)
		if err := w.Watch(outpoint, "a"); err != nil {
			t.Fatal(err)
		}
		runWatcher(t, w)
		time.Sleep(100 * time.Millisecond)
		if got := spends.all(); len(got) != 0 {
			t.Fatalf("hostile claim was dispatched: %v", got)
		}
	})

	t.Run("genuine spend is dispatched", func(t *testing.T) {
		url := wocSpentServer(t, spend.TxID().String(), "confirmed")
		w := New(Config{WoCBase: url, RequestGap: time.Millisecond, PollInterval: 10 * time.Millisecond, Verifier: ScriptVerifier(src)})
		var spends spendLog
		w.OnSpent("a", spends.add)
		if err := w.Watch(outpoint, "a"); err != nil {
			t.Fatal(err)
		}
		runWatcher(t, w)
		deadline := time.Now().Add(2 * time.Second)
		for len(spends.all()) == 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if got := spends.all(); len(got) == 0 || got[0] != outpoint+">"+spend.TxID().String() {
			t.Fatalf("genuine poll spend not reported: %v", got)
		}
	})
}

// TestResolveFailsClosedWithNoVerifierConfigured proves a provider's
// "spent" is unusable with no Verifier at all — the fail-closed default —
// regardless of whether the claim happens to be genuine.
func TestResolveFailsClosedWithNoVerifierConfigured(t *testing.T) {
	_, spend, _ := genuineSpend()
	url := wocSpentServer(t, spend.TxID().String(), "confirmed")
	w := New(Config{WoCBase: url, RequestGap: time.Microsecond})
	spent, _, err := w.Check(context.Background(), txA+"_0")
	if err == nil || spent {
		t.Fatalf("got spent=%v err=%v, want an error and never spent=true with no verifier configured", spent, err)
	}
}

// TestResolveTriesTheNextConfiguredProviderInOrder: a provider with nothing
// usable (Bitails' "unknown", what it answers for a spent output) is passed
// over for the next configured provider, whose genuine spend verifies.
func TestResolveTriesTheNextConfiguredProviderInOrder(t *testing.T) {
	source, spend, src := genuineSpend()
	stub := newProviderStub(t).
		set(txsource.Bitails, answerSpentBy(spend.TxID().String())).
		set(txsource.BananaBlocks, answerSpentBy(spend.TxID().String()))
	w := New(Config{RequestGap: time.Millisecond, Verifier: ScriptVerifier(src), Providers: stub.providers(t, txsource.Bitails, txsource.BananaBlocks)})

	got, by, err := w.Check(context.Background(), source.TxID().String()+"_0")
	if err != nil || !got || by != spend.TxID().String() {
		t.Fatalf("got spent=%v by=%q err=%v, want the second provider's genuine spend", got, by, err)
	}
}

// TestResolveSecondOpinionOverridesAnUnspentFirstAnswer: a usable "unspent"
// gets exactly one second opinion, and a verified spend from it wins.
func TestResolveSecondOpinionOverridesAnUnspentFirstAnswer(t *testing.T) {
	source, spend, src := genuineSpend()
	stub := newProviderStub(t).
		set(txsource.Bitails, answerUnspent).
		set(txsource.BananaBlocks, answerSpentBy(spend.TxID().String()))
	w := New(Config{RequestGap: time.Millisecond, Verifier: ScriptVerifier(src), Providers: stub.providers(t, txsource.Bitails, txsource.BananaBlocks)})

	got, by, err := w.Check(context.Background(), source.TxID().String()+"_0")
	if err != nil || !got || by != spend.TxID().String() {
		t.Fatalf("got spent=%v by=%q err=%v, want the second opinion's verified spend to override", got, by, err)
	}
	if n := stub.count(txsource.BananaBlocks); n != 1 {
		t.Fatalf("a second opinion must ask exactly once, got %d calls", n)
	}
}

// TestResolveSecondOpinionAgreeingLeavesUnspentStandingUncounted: a second
// opinion that agrees leaves the first "unspent" standing, uncounted.
func TestResolveSecondOpinionAgreeingLeavesUnspentStandingUncounted(t *testing.T) {
	source, _, src := genuineSpend()
	stub := newProviderStub(t).set(txsource.Bitails, answerUnspent).set(txsource.BananaBlocks, answerUnspent)
	w := New(Config{RequestGap: time.Millisecond, Verifier: ScriptVerifier(src), Providers: stub.providers(t, txsource.Bitails, txsource.BananaBlocks)})

	spent, _, err := w.Check(context.Background(), source.TxID().String()+"_0")
	if err != nil || spent {
		t.Fatalf("got spent=%v err=%v, want unspent", spent, err)
	}
	if got := w.SecondOpinionsSkipped(); got != 0 {
		t.Fatalf("SecondOpinionsSkipped = %d, want 0", got)
	}
}

// TestResolveSecondOpinionSkippedForPacingIsCounted: a second opinion its
// provider's own gate refuses (never asked) is counted.
func TestResolveSecondOpinionSkippedForPacingIsCounted(t *testing.T) {
	source, _, src := genuineSpend()
	stub := newProviderStub(t).set(txsource.Bitails, answerUnspent).set(txsource.BananaBlocks, answerStatus(http.StatusTooManyRequests))
	providers := stub.providers(t, txsource.Bitails, txsource.BananaBlocks)
	// A 429 from some earlier, unrelated call puts BananaBlocks' shared gate
	// into its cool-down.
	if _, _, _, err := providers.SpentStatus(context.Background(), txsource.BananaBlocks, strings.Repeat("1", 64), 0); err == nil {
		t.Fatal("expected the priming call to fail")
	}
	w := New(Config{RequestGap: time.Millisecond, Verifier: ScriptVerifier(src), Providers: providers})

	spent, _, err := w.Check(context.Background(), source.TxID().String()+"_0")
	if err != nil || spent {
		t.Fatalf("got spent=%v err=%v, want the first provider's unspent answer to stand", spent, err)
	}
	if got := w.SecondOpinionsSkipped(); got != 1 {
		t.Fatalf("SecondOpinionsSkipped = %d, want 1", got)
	}
	if n := stub.count(txsource.BananaBlocks); n != 1 {
		t.Fatalf("a gated second opinion must be refused before any request: %d calls", n)
	}
}

// TestDetailedSecondOpinionSkippedForPacingFailsClosed: a second opinion its
// provider's own gate refuses (never asked) is counted.
func TestDetailedSecondOpinionSkippedForPacingFailsClosed(t *testing.T) {
	setSecondOpinionTimeout(t, 50*time.Millisecond)
	source, _, src := genuineSpend()
	stub := newProviderStub(t).set(txsource.Bitails, answerUnspent).set(txsource.BananaBlocks, answerStatus(http.StatusTooManyRequests))
	providers := stub.providers(t, txsource.Bitails, txsource.BananaBlocks)
	// A 429 from some earlier, unrelated call puts BananaBlocks' shared gate
	// into its cool-down.
	if _, _, _, err := providers.SpentStatus(context.Background(), txsource.BananaBlocks, strings.Repeat("1", 64), 0); err == nil {
		t.Fatal("expected the priming call to fail")
	}
	w := New(Config{RequestGap: time.Millisecond, Verifier: ScriptVerifier(src), Providers: providers})

	spent, _, err := resolveForDetailedCheck(context.Background(), w, source.TxID().String()+"_0")
	if !errors.Is(err, errNoUsableAnswer) || spent {
		t.Fatalf("got spent=%v err=%v, want mandatory confirmation to fail closed", spent, err)
	}
	if got := w.SecondOpinionsSkipped(); got != 1 {
		t.Fatalf("SecondOpinionsSkipped = %d, want 1", got)
	}
	if n := stub.count(txsource.BananaBlocks); n != 1 {
		t.Fatalf("a gated second opinion must be refused before any request: %d calls", n)
	}
}

// TestSecondOpinionCountsOnlyGateRefusals: a second opinion that was asked
// and answered with an error (a 429 reply included) is not counted as
// skipped; only a gate refusal is.
func TestSecondOpinionCountsOnlyGateRefusals(t *testing.T) {
	for _, code := range []int{http.StatusTooManyRequests, http.StatusInternalServerError} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			stub := newProviderStub(t).set(txsource.Bitails, answerUnspent).set(txsource.BananaBlocks, answerStatus(code))
			w := New(Config{RequestGap: time.Millisecond, Verifier: alwaysVerified, Providers: stub.providers(t, txsource.Bitails, txsource.BananaBlocks)})
			spent, _, err := w.Check(context.Background(), fakeOutpoint(code))
			if err != nil || spent {
				t.Fatalf("got spent=%v err=%v, want the first answer to stand", spent, err)
			}
			if n := stub.count(txsource.BananaBlocks); n != 1 {
				t.Fatalf("the second opinion was asked %d times, want 1", n)
			}
			if got := w.SecondOpinionsSkipped(); got != 0 {
				t.Fatalf("SecondOpinionsSkipped = %d after an answered second opinion, want 0", got)
			}
		})
	}
}

// TestDetailedSecondOpinionCountsOnlyGateRefusals: a second opinion that was asked
// and answered with an error (a 429 reply included) is not counted as
// skipped; only a gate refusal is.
func TestDetailedSecondOpinionCountsOnlyGateRefusals(t *testing.T) {
	for _, code := range []int{http.StatusTooManyRequests, http.StatusInternalServerError} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			stub := newProviderStub(t).set(txsource.Bitails, answerUnspent).set(txsource.BananaBlocks, answerStatus(code))
			w := New(Config{RequestGap: time.Millisecond, Verifier: alwaysVerified, Providers: stub.providers(t, txsource.Bitails, txsource.BananaBlocks)})
			spent, _, err := resolveForDetailedCheck(context.Background(), w, fakeOutpoint(code))
			if !errors.Is(err, errNoUsableAnswer) || spent {
				t.Fatalf("got spent=%v err=%v, want mandatory confirmation to fail closed", spent, err)
			}
			if n := stub.count(txsource.BananaBlocks); n != 1 {
				t.Fatalf("the second opinion was asked %d times, want 1", n)
			}
			if got := w.SecondOpinionsSkipped(); got != 0 {
				t.Fatalf("SecondOpinionsSkipped = %d after an answered second opinion, want 0", got)
			}
		})
	}
}

// TestSecondOpinionOnlyFromAProviderThatCanNameASpend: Bitails, which can
// never name a spender, is never asked for a second opinion; the next
// provider after it that can name one is, and none before the answer's.
func TestSecondOpinionOnlyFromAProviderThatCanNameASpend(t *testing.T) {
	t.Run("skips Bitails for the next that can name a spend", func(t *testing.T) {
		stub := newProviderStub(t).set(txsource.BananaBlocks, answerUnspent).
			set(txsource.Bitails, answerUnspent).set(txsource.WhatsOnChain, answerUnspent)
		w := New(Config{RequestGap: time.Millisecond, Verifier: alwaysVerified,
			Providers: stub.providers(t, txsource.BananaBlocks, txsource.Bitails, txsource.WhatsOnChain)})
		if spent, _, err := w.Check(context.Background(), fakeOutpoint(1)); err != nil || spent {
			t.Fatalf("got spent=%v err=%v, want unspent", spent, err)
		}
		if n := stub.count(txsource.Bitails); n != 0 {
			t.Fatalf("Bitails was asked %d times for a second opinion", n)
		}
		if n := stub.count(txsource.WhatsOnChain); n != 1 {
			t.Fatalf("WhatsOnChain was asked %d times, want 1 second opinion", n)
		}
	})
	t.Run("no wrap-around and no Bitails", func(t *testing.T) {
		stub := newProviderStub(t).set(txsource.WhatsOnChain, answerUnspent).set(txsource.Bitails, answerUnspent)
		w := New(Config{RequestGap: time.Millisecond, Verifier: alwaysVerified,
			Providers: stub.providers(t, txsource.WhatsOnChain, txsource.Bitails)})
		if spent, _, err := w.Check(context.Background(), fakeOutpoint(2)); err != nil || spent {
			t.Fatalf("got spent=%v err=%v, want unspent", spent, err)
		}
		if n := stub.count(txsource.Bitails); n != 0 {
			t.Fatalf("Bitails was asked %d times; it cannot name a spend", n)
		}
		if n := stub.count(txsource.WhatsOnChain); n != 1 {
			t.Fatalf("WhatsOnChain was asked %d times, want 1", n)
		}
	})
}

// TestSecondOpinionUsesEveryIndependentProvider proves an unspent-only
// provider counts and the mandatory walk stops after its second agreement.
func TestSecondOpinionUsesEveryIndependentProvider(t *testing.T) {
	t.Run("unspent-only provider confirms", func(t *testing.T) {
		stub := newProviderStub(t).set(txsource.BananaBlocks, answerUnspent).
			set(txsource.Bitails, answerUnspent).set(txsource.WhatsOnChain, answerUnspent)
		w := New(Config{RequestGap: time.Millisecond, Verifier: alwaysVerified,
			Providers: stub.providers(t, txsource.BananaBlocks, txsource.Bitails, txsource.WhatsOnChain)})
		if spent, _, err := resolveForDetailedCheck(context.Background(), w, fakeOutpoint(1)); err != nil || spent {
			t.Fatalf("got spent=%v err=%v, want unspent", spent, err)
		}
		if n := stub.count(txsource.Bitails); n != 1 {
			t.Fatalf("unspent-only provider was asked %d times, want 1", n)
		}
		if n := stub.count(txsource.WhatsOnChain); n != 0 {
			t.Fatalf("provider after two agreements was asked %d times", n)
		}
	})
	t.Run("unspent-only provider confirms at end", func(t *testing.T) {
		stub := newProviderStub(t).set(txsource.WhatsOnChain, answerUnspent).set(txsource.Bitails, answerUnspent)
		w := New(Config{RequestGap: time.Millisecond, Verifier: alwaysVerified,
			Providers: stub.providers(t, txsource.WhatsOnChain, txsource.Bitails)})
		if spent, _, err := resolveForDetailedCheck(context.Background(), w, fakeOutpoint(2)); err != nil || spent {
			t.Fatalf("got spent=%v err=%v, want unspent", spent, err)
		}
		if n := stub.count(txsource.Bitails); n != 1 {
			t.Fatalf("unspent-only provider was asked %d times, want 1", n)
		}
		if n := stub.count(txsource.WhatsOnChain); n != 1 {
			t.Fatalf("WhatsOnChain was asked %d times, want 1", n)
		}
	})
}

func TestSecondOpinionWrapsProviderOrder(t *testing.T) {
	stub := newProviderStub(t).set(txsource.WhatsOnChain, answerUnspent).
		set(txsource.Bitails, answerUnspent).set(txsource.BananaBlocks, answerStatus(http.StatusInternalServerError))
	providers := stub.providers(t, txsource.WhatsOnChain, txsource.Bitails, txsource.BananaBlocks)
	if _, _, _, err := providers.SpentStatus(context.Background(), txsource.WhatsOnChain, fakeOutpoint(2)[:64], 0); err != nil {
		t.Fatal(err)
	}
	w := New(Config{RequestGap: time.Millisecond, Verifier: alwaysVerified,
		Providers: providers})
	if spent, _, err := resolveForDetailedCheck(context.Background(), w, fakeOutpoint(3)); err != nil || spent {
		t.Fatalf("spent=%v err=%v, want wrapped agreement", spent, err)
	}
	if got := stub.count(txsource.WhatsOnChain); got != 2 {
		t.Fatalf("first provider calls=%d, want prime plus wrapped confirmation", got)
	}
}

// TestResolveFailsClosedOnTheProvidersPathWithNoVerifier: with Providers
// set but no Verifier, a genuine claimed spend is still never reported.
func TestResolveFailsClosedOnTheProvidersPathWithNoVerifier(t *testing.T) {
	source, spend, _ := genuineSpend()
	stub := newProviderStub(t).set(txsource.BananaBlocks, answerSpentBy(spend.TxID().String()))
	w := New(Config{RequestGap: time.Millisecond, Providers: stub.providers(t, txsource.BananaBlocks)})
	spent, _, err := w.Check(context.Background(), source.TxID().String()+"_0")
	if !errors.Is(err, errNoUsableAnswer) || !errors.Is(err, errNoVerifier) || spent {
		t.Fatalf("got spent=%v err=%v, want errNoUsableAnswer naming the missing verifier", spent, err)
	}
}
