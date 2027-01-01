package sitewatch

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/ordtrack"
)

func waitForWatchSlot(t *testing.T, slot chan struct{}) {
	t.Helper()
	select {
	case slot <- struct{}{}:
		<-slot
	case <-time.After(2 * time.Second):
		t.Fatal("provider did not release its slot")
	}
}

func TestWatchAcceptancePinnedExpectedSlot(t *testing.T) {
	f := setup(t, false)
	aOrigin, bOrigin := f.cfg.Sites[siteA].Origin, point(200)
	f.cfg.Sites[siteB] = SiteConfig{Origin: bOrigin}
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var aCalls, bCalls atomic.Int32
	aLatest := aOrigin
	r := NewRunner(f.open(), RunnerConfig{Interval: 400 * time.Millisecond,
		Resolve: func(_ context.Context, origin string, seq int) (content.VersionLocation, error) {
			if seq >= 0 {
				return content.VersionLocation{}, content.ErrNoVersion
			}
			if origin == aOrigin {
				return content.VersionLocation{Outpoint: aLatest, ContentOutpoint: aLatest}, nil
			}
			return content.VersionLocation{Outpoint: bOrigin, ContentOutpoint: bOrigin}, nil
		},
		ReadContent: func(_ context.Context, outpoint string) ([]byte, string, error) {
			if outpoint == aOrigin {
				aCalls.Add(1)
				<-release
				// This result arrives after its observation has been replaced.
				return []byte("invalid map"), "ord-fs/json", nil
			}
			if outpoint == bOrigin {
				bCalls.Add(1)
			} else {
				aCalls.Add(1)
			}
			return []byte("healthy"), "text/html", nil
		},
		ReadLink: func(_ context.Context, origin string, seq int) (ordtrack.WatchedLink, error) {
			if origin != bOrigin || seq != 0 {
				return ordtrack.WatchedLink{}, content.ErrNoVersion
			}
			return ordtrack.WatchedLink{Origin: bOrigin, Outpoint: bOrigin, Content: bOrigin}, nil
		},
	})
	a, b := r.expected.sites[siteA], r.expected.sites[siteB]
	r.Pass(t.Context())
	for i := 1; i <= 3; i++ {
		aLatest = point(1000 + i)
		r.Pass(t.Context())
		assertVersion(t, r.Store, siteA, New, uint64(i), "")
		view := b.value.Load()
		if view.config.value != "none" || view.history.value == nil ||
			!reflect.DeepEqual(view.history.value.content, map[string]struct{}{bOrigin: {}}) {
			t.Fatalf("B did not complete while A was pinned: %+v", view)
		}
		if view := a.value.Load(); view.Identity.Content != aLatest || view.config.value != "not_observed" ||
			aCalls.Load() != 1 || bCalls.Load() != 1 {
			t.Fatalf("pass %d: A = %+v, content calls A/B = %d/%d", i, view, aCalls.Load(), bCalls.Load())
		}
	}
	unblock()
	waitForWatchSlot(t, a.slot)
	if view := a.value.Load(); view.config.value != "not_observed" {
		t.Fatalf("late result changed A to %+v", view)
	}
	r.Pass(t.Context())
	if view := a.value.Load(); view.config.value != "none" || aCalls.Load() != 2 {
		t.Fatalf("fresh A = %+v after %d calls", view, aCalls.Load())
	}
}

func TestWatchAdvisoryHistoryWithPinnedExpectedRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setup(t, false)
		started, release := make(chan struct{}), make(chan struct{})
		defer close(release)
		const interval = time.Second
		r := NewRunner(f.open(), RunnerConfig{Interval: interval,
			Resolve: func(_ context.Context, _ string, seq int) (content.VersionLocation, error) {
				if seq == -1 {
					return content.VersionLocation{Outpoint: point(3), ContentOutpoint: point(3), Seq: 2}, nil
				}
				return content.VersionLocation{Outpoint: point(seq + 1), ContentOutpoint: point(seq + 1), Seq: seq}, nil
			},
			ReadContent: func(context.Context, string) ([]byte, string, error) {
				close(started)
				<-release
				return []byte("healthy"), "text/html", nil
			},
		})
		before := time.Now()
		r.Pass(t.Context())
		if elapsed := time.Since(before); elapsed < interval/2 {
			t.Errorf("pass returned after %s before the expected worker's deadline", elapsed)
		}
		select {
		case <-started:
		default:
			t.Fatal("expected-content read never started")
		}
		history, complete := r.ContentHistory(siteA)
		want := map[string]struct{}{point(1): {}, point(2): {}, point(3): {}}
		if !complete || !reflect.DeepEqual(history, want) {
			t.Errorf("advisory history = %v, complete = %t, want both predecessors and tip", history, complete)
		}
		_, at, complete := r.StatusSnapshot()
		if !complete || !at.Equal(f.now) {
			t.Errorf("pass status = %s, complete = %t, want %s and complete", at, complete, f.now)
		}
	})
}

type pinnedWatchCalls struct {
	started chan struct{}
	release chan struct{}
	calls   atomic.Int32
	active  atomic.Int32
}

func (p *pinnedWatchCalls) block() {
	p.calls.Add(1)
	p.active.Add(1)
	p.started <- struct{}{}
	<-p.release
	p.active.Add(-1)
}

func TestWatchAcceptancePinnedProviderCeiling(t *testing.T) {
	const sites = 16
	const maxPinned = 33 // 16 latest, 16 expected and 1 runner-wide advisory history.
	f := setup(t, false)
	clear(f.cfg.Sites)
	for i := 0; i < sites; i++ {
		f.cfg.Sites[fmt.Sprintf("site-%02d.example", i)] = SiteConfig{Origin: point(100 + i)}
	}
	latest := pinnedWatchCalls{started: make(chan struct{}, 4*sites), release: make(chan struct{})}
	expected := pinnedWatchCalls{started: make(chan struct{}, 4*sites), release: make(chan struct{})}
	history := pinnedWatchCalls{started: make(chan struct{}, 4*sites), release: make(chan struct{})}
	unblockLatest := sync.OnceFunc(func() { close(latest.release) })
	unblockExpected := sync.OnceFunc(func() { close(expected.release) })
	unblockHistory := sync.OnceFunc(func() { close(history.release) })
	defer unblockLatest()
	defer unblockExpected()
	defer unblockHistory()
	var pinLatest, pinContent atomic.Bool
	pinContent.Store(true)
	r := NewRunner(f.open(), RunnerConfig{Interval: 2 * time.Second,
		Resolve: func(_ context.Context, origin string, seq int) (content.VersionLocation, error) {
			if seq >= 0 {
				history.block()
				return content.VersionLocation{Outpoint: point(99), ContentOutpoint: point(99)}, nil
			}
			if pinLatest.Load() {
				latest.block()
				return content.VersionLocation{Outpoint: point(900), ContentOutpoint: point(900)}, nil
			}
			return content.VersionLocation{Outpoint: origin, ContentOutpoint: origin, Seq: 1}, nil
		},
		ReadContent: func(_ context.Context, _ string) ([]byte, string, error) {
			if pinContent.Load() {
				expected.block()
				return []byte("invalid map"), "ord-fs/json", nil
			}
			return []byte("healthy"), "text/html", nil
		},
	})
	startAndCancel := func(p *pinnedWatchCalls) {
		t.Helper()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan struct{})
		go func() {
			r.Pass(ctx)
			close(done)
		}()
		for i := 0; i < sites; i++ {
			requireWatchSignal(t, p.started, 2*time.Second, "not all provider slots could start")
		}
		if p == &expected {
			requireWatchSignal(t, history.started, 2*time.Second, "advisory history could not start while expected reads were pinned")
		}
		cancel()
		requireWatchSignal(t, done, 2*time.Second, "pass waited for pinned providers after cancellation")
	}
	startAndCancel(&expected)
	pinLatest.Store(true)
	startAndCancel(&latest)
	for i := 0; i < 3; i++ {
		r.Pass(t.Context())
		for kind, p := range map[string]*pinnedWatchCalls{"latest": &latest, "content": &expected} {
			if calls, active := p.calls.Load(), p.active.Load(); calls != sites || active != sites {
				t.Fatalf("pass %d: %s provider calls/active = %d/%d, want %d/%d", i, kind, calls, active, sites, sites)
			}
		}
		if calls, active := history.calls.Load(), history.active.Load(); calls != 1 || active != 1 ||
			latest.active.Load()+expected.active.Load()+active != maxPinned {
			t.Fatalf("pass %d: history calls/active = %d/%d, want 1/1 and %d total active", i, calls, active, maxPinned)
		}
	}
	pinLatest.Store(false)
	pinContent.Store(false)
	unblockLatest()
	unblockExpected()
	unblockHistory()
	waitForWatchSlot(t, r.historyInFlight)
	for name, slot := range r.latestInFlight {
		waitForWatchSlot(t, slot)
		waitForWatchSlot(t, r.expected.sites[name].slot)
	}
	r.Pass(t.Context())
	for name, site := range r.expected.sites {
		if view := site.value.Load(); view.Identity.Content != f.cfg.Sites[name].Origin ||
			view.Epoch != 0 || view.config.value != "none" {
			t.Fatalf("%s did not complete fresh work: %+v", name, view)
		}
	}
}

func TestWatchAcceptanceReservationSettlement(t *testing.T) {
	const reservation = gateway.SiteMapMaxBytes
	sourceErr := errors.New("provider failed")
	for _, tc := range []struct {
		name     string
		body     []byte
		err      error
		deadline bool
		carry    bool
		want     int
	}{
		{name: "success", body: []byte("body"), want: 4},
		{name: "known-error", body: []byte("partial"), err: sourceErr, want: 7},
		{name: "unknown-error", err: sourceErr, want: reservation},
		{name: "timeout-return", deadline: true, want: reservation},
		{name: "late-success", body: []byte("late"), carry: true, want: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newExpectedRunner([]string{siteA})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			site := e.sites[siteA]
			readCtx := ctx
			if tc.deadline {
				deadlineCtx, stop := context.WithTimeout(ctx, 250*time.Millisecond)
				defer stop()
				readCtx = deadlineCtx
			}
			first := &expectedPass{budget: &e.bytes}
			work := expectedWork{pass: first, site: site.begin(readCtx)}
			started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			var accepted bool
			var deadlineErr error
			go func() {
				_, accepted = work.fact(&e.cache, contentKey{outpoint: point(1)}, func(ctx context.Context, _ string) ([]byte, string, error) {
					close(started)
					if tc.deadline {
						<-ctx.Done()
						deadlineErr = ctx.Err()
						return nil, "", deadlineErr
					}
					<-release
					return tc.body, "text/html", tc.err
				})
				close(done)
			}()
			requireWatchSignal(t, started, time.Second, "provider did not reserve and start")
			var second *expectedPass
			if tc.carry {
				cancel()
				requireWatchSignal(t, done, time.Second, "canceled pass waited for provider")
				site.begin(t.Context())
				second = &expectedPass{budget: &e.bytes}
				if second.reserve(passBytes-reservation+1) || !second.reserve(passBytes-reservation) {
					t.Fatal("next pass did not inherit exactly one pinned reservation")
				}
			}
			unblock()
			requireWatchSignal(t, done, time.Second, "read did not return to its pass")
			waitForWatchSlot(t, site.slot)
			if tc.deadline && deadlineErr != context.DeadlineExceeded {
				t.Fatalf("provider timeout = %v, want deadline exceeded", deadlineErr)
			}
			if (second == nil && e.bytes.outstanding != 0) || first.spent != tc.want ||
				accepted != (tc.err == nil && !tc.deadline && !tc.carry) {
				t.Fatalf("settlement: outstanding=%d charged=%d accepted=%t", e.bytes.outstanding, first.spent, accepted)
			}
			if second != nil {
				if e.bytes.outstanding != passBytes-reservation || second.spent != 0 ||
					!second.reserve(reservation) || second.reserve(1) {
					t.Fatalf("late return mischarged next pass: outstanding=%d charged=%d", e.bytes.outstanding, second.spent)
				}
				second.settle(passBytes-reservation, 0)
				second.settle(reservation, 0)
				if e.bytes.outstanding != 0 {
					t.Fatalf("reservations after settlement = %d", e.bytes.outstanding)
				}
			}
		})
	}
}
