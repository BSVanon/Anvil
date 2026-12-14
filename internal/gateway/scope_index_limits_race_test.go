package gateway

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

type firstScopeFetchBlocker struct {
	inner   contentFetcher
	started chan struct{}
	release chan struct{}
	first   atomic.Bool
}

func (b *firstScopeFetchBlocker) Inscription(ctx context.Context, txid string, vout int) ([]byte, string, error) {
	if b.first.CompareAndSwap(false, true) {
		close(b.started)
		select {
		case <-b.release:
		case <-ctx.Done():
			return nil, "", ctx.Err()
		}
	}
	return b.inner.Inscription(ctx, txid, vout)
}

type signalingVersions struct {
	DefaultVersions
	latest string
	calls  chan int
	count  atomic.Int64
}

func (v *signalingVersions) Latest(string) (string, error) {
	call := int(v.count.Add(1))
	v.calls <- call
	return v.latest, nil
}

func awaitVersionCall(t *testing.T, calls <-chan int, want int) {
	t.Helper()
	select {
	case got := <-calls:
		if got != want {
			t.Fatalf("version call = %d, want %d", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for version call %d", want)
	}
}

func TestScopeIndexRejectsOldLimitCompletionAfterNewLimitPublishes(t *testing.T) {
	origin := testOutpoint(12300, 0)
	children := make([]string, 150)
	g := newGraphContent()
	var body string
	for i := range children {
		children[i] = testOutpoint(12301+i, 0)
		body += ref(children[i])
		g.set(children[i], "leaf")
	}
	g.set(origin, body)
	blocker := &firstScopeFetchBlocker{inner: g, started: make(chan struct{}), release: make(chan struct{})}
	oldLimits := ScopeLimits{MaxDepth: 4, MaxOutpoints: 100, MaxBytes: 32 << 20}
	newLimits := ScopeLimits{MaxDepth: 4, MaxOutpoints: 200, MaxBytes: 32 << 20}
	versions := &signalingVersions{latest: origin, calls: make(chan int, 16)}
	x, _ := newTestIndex(t, blocker, versions, func(cfg *ScopeIndexConfig) {
		cfg.ScopeLimits = oldLimits
		cfg.workers = 2
		cfg.tick = time.Hour
		cfg.versionPoll = time.Nanosecond
		cfg.wakeGap = time.Nanosecond
	})
	x.SetOrigins([]string{origin})
	select {
	case <-x.kick:
	default:
	}
	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	go func() { defer close(runDone); x.Run(ctx) }()
	released := false
	defer func() {
		if !released {
			close(blocker.release)
		}
		cancel()
		select {
		case <-runDone:
		case <-time.After(5 * time.Second):
			t.Error("ScopeIndex.Run did not stop")
		}
	}()
	awaitVersionCall(t, versions.calls, 1)
	select {
	case <-blocker.started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for old-limit fetch")
	}

	x.SetLimits(map[string]ScopeLimits{origin: newLimits})
	awaitVersionCall(t, versions.calls, 2)
	awaitVersionCall(t, versions.calls, 3) // new worker finished; this round publishes it
	x.wake()
	awaitVersionCall(t, versions.calls, 4) // the publishing round completed
	target := children[len(children)-1]
	if !x.Has(target) {
		t.Fatal("new-limit result was not published")
	}
	x.mu.Lock()
	newResult := x.entries[origin].result
	x.mu.Unlock()
	if newResult == nil || newResult.limits != newLimits {
		t.Fatalf("published limits = %#v", newResult)
	}

	close(blocker.release)
	released = true
	awaitVersionCall(t, versions.calls, 5) // stale worker finished before waking this round
	x.mu.Lock()
	kept := x.entries[origin].result
	x.mu.Unlock()
	if kept != newResult || !x.Has(target) {
		t.Fatal("old-limit completion replaced the published new-limit result")
	}
	if got := x.scope.cacheGet(scopeCacheKey(origin, origin, newLimits)); got != newResult {
		t.Fatal("old-limit completion displaced the new-limit cache entry")
	}
}
