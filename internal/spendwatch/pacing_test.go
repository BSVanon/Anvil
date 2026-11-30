package spendwatch

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/txsource"
)

type pollFailureHandler struct {
	failed chan struct{}
	once   sync.Once
}

func (h *pollFailureHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *pollFailureHandler) Handle(_ context.Context, record slog.Record) error {
	if record.Message == "spend poll failed" {
		h.once.Do(func() { close(h.failed) })
	}
	return nil
}

func (h *pollFailureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *pollFailureHandler) WithGroup(string) slog.Handler      { return h }

// productionOrder is the provider order a node is configured with by
// default: every provider, each with its real gate.
var productionOrder = []string{txsource.WhatsOnChain, txsource.BananaBlocks, txsource.Bitails}

// allUnspent is a stub where every provider answers "unspent".
func allUnspent(t *testing.T) *providerStub {
	stub := newProviderStub(t)
	for _, name := range productionOrder {
		stub.set(name, answerUnspent)
	}
	return stub
}

// primeGates makes one call to each provider, so each one's gate refuses
// any call made right after it for its pacing gap.
func primeGates(t *testing.T, p *txsource.Providers) {
	t.Helper()
	for _, name := range p.Names() {
		if _, _, _, err := p.SpentStatus(context.Background(), name, fakeOutpoint(0)[:64], 0); err != nil {
			t.Fatalf("priming %s: %v", name, err)
		}
	}
}

func (w *Watcher) cacheLen() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.cache)
}

// TestBackToBackChecksAllSucceed: pacing is a delay, never an answer. Six
// Checks one straight after another, more than every provider's pacing
// allows at once, all succeed: each one asks whichever provider its gate
// allows, and once none does, waits for the first to free.
func TestBackToBackChecksAllSucceed(t *testing.T) {
	stub := allUnspent(t)
	w := New(Config{RequestGap: time.Millisecond, Verifier: alwaysVerified, Providers: stub.providers(t, productionOrder...)})
	start := time.Now()
	for i := 0; i < 6; i++ {
		spent, _, err := w.Check(context.Background(), fakeOutpoint(100+i))
		if err != nil || spent {
			t.Fatalf("check %d: spent=%v err=%v, want unspent", i, spent, err)
		}
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("six checks took %v", took)
	}
}

// TestPollHonoursRequestGapOnTheProvidersPath: the poll loop waits on the
// Watcher's own limiter once per lookup, with Providers set as without
// them, and Check shares that limiter.
func TestPollHonoursRequestGapOnTheProvidersPath(t *testing.T) {
	stub := allUnspent(t)
	w := New(Config{RequestGap: time.Hour, PollInterval: time.Millisecond, Verifier: alwaysVerified, Providers: stub.providers(t, productionOrder...)})
	for i := 0; i < 5; i++ {
		if err := w.Watch(fakeOutpoint(200+i), "a"); err != nil {
			t.Fatal(err)
		}
	}
	runWatcher(t, w)
	waitFor(t, "the first poll", func() bool { polls, _ := w.Stats(); return polls >= 1 })
	time.Sleep(300 * time.Millisecond)
	if polls, _ := w.Stats(); polls != 1 {
		t.Fatalf("%d polls ran inside a one-hour request gap, want 1", polls)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, _, err := w.Check(ctx, fakeOutpoint(300)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Check inside the poll's request gap: got %v, want ctx's deadline error", err)
	}
}

// TestCheckWaitsWhenEveryGateIsBusy: with every provider's gate refusing
// right now, Check waits for the first to free, then succeeds.
func TestCheckWaitsWhenEveryGateIsBusy(t *testing.T) {
	stub := allUnspent(t)
	p := stub.providers(t, productionOrder...)
	w := New(Config{RequestGap: time.Millisecond, Verifier: alwaysVerified, Providers: p})
	primeGates(t, p)
	start := time.Now()
	spent, _, err := w.Check(context.Background(), fakeOutpoint(400))
	if err != nil || spent {
		t.Fatalf("spent=%v err=%v, want unspent after waiting", spent, err)
	}
	if waited := time.Since(start); waited < 50*time.Millisecond {
		t.Fatalf("returned after %v; every gate was busy, so it should have waited", waited)
	}
}

// TestCheckWaitingOnBusyGatesHonoursCtx: ctx ending while Check waits for a
// gate gives ctx's error and caches nothing, so the next Check looks the
// outpoint up again and gets the answer.
func TestCheckWaitingOnBusyGatesHonoursCtx(t *testing.T) {
	stub := allUnspent(t)
	p := stub.providers(t, productionOrder...)
	w := New(Config{RequestGap: time.Millisecond, Verifier: alwaysVerified, Providers: p})
	primeGates(t, p)
	asked := func() (n int) {
		for _, name := range productionOrder {
			n += stub.count(name)
		}
		return n
	}
	before := asked()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, _, err := w.Check(ctx, fakeOutpoint(500)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want ctx's deadline error", err)
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("returned %v after a 30ms deadline", took)
	}
	if n := w.cacheLen(); n != 0 {
		t.Fatalf("%d answers cached after ctx ended", n)
	}
	if n := asked(); n != before {
		t.Fatalf("%d requests made while every gate was busy", n-before)
	}

	spent, _, err := w.Check(context.Background(), fakeOutpoint(500))
	if err != nil || spent {
		t.Fatalf("next check: spent=%v err=%v, want unspent", spent, err)
	}
	if asked() == before {
		t.Fatal("the next check did not look the outpoint up again")
	}
}

func TestPollProviderWalkGetsDefaultDeadline(t *testing.T) {
	oldTimeout := resolveWithoutDeadlineTimeout
	resolveWithoutDeadlineTimeout = 75 * time.Millisecond
	t.Cleanup(func() { resolveWithoutDeadlineTimeout = oldTimeout })

	providers := regressionProviders(t, func(*http.Request) (*http.Response, error) {
		return regressionResponse(http.StatusTooManyRequests, `{"error":"paced"}`), nil
	}, txsource.BananaBlocks)
	if _, _, _, err := providers.SpentStatus(t.Context(), txsource.BananaBlocks, fakeOutpoint(599)[:64], 0); err == nil {
		t.Fatal("429 did not pace the provider gate")
	}
	handler := &pollFailureHandler{failed: make(chan struct{})}
	w := New(Config{
		PollInterval: time.Hour, RequestGap: time.Nanosecond, Logger: slog.New(handler),
		Verifier: alwaysVerified, Providers: providers,
	})
	outpoint := fakeOutpoint(600)
	if err := w.Watch(outpoint, "deadline"); err != nil {
		t.Fatal(err)
	}
	w.mu.Lock()
	w.watched[outpoint].due = time.Now()
	w.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	start := time.Now()
	go func() {
		w.Run(ctx)
		close(done)
	}()
	select {
	case <-handler.failed:
	case <-time.After(time.Second):
		cancel()
		<-done
		t.Fatal("poll did not end its paced provider walk at the default deadline")
	}
	if elapsed := time.Since(start); elapsed < resolveWithoutDeadlineTimeout/2 || elapsed > time.Second {
		cancel()
		<-done
		t.Fatalf("poll walk ended after %v, want the %v default bound", elapsed, resolveWithoutDeadlineTimeout)
	}
	cancel()
	<-done
	if polls, failed := w.Stats(); polls != 1 || failed != 1 {
		t.Fatalf("polls/errors=%d/%d, want 1/1", polls, failed)
	}
}
