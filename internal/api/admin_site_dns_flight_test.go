package api

import (
	"context"
	"fmt"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// blockedSiteDNS is a resolver whose address lookup waits until released and
// counts the lookups that have started.
type blockedSiteDNS struct {
	release chan struct{}
	started atomic.Int64
}

func newBlockedSiteDNS() *blockedSiteDNS { return &blockedSiteDNS{release: make(chan struct{})} }

func (b *blockedSiteDNS) LookupIPAddr(context.Context, string) ([]net.IPAddr, error) {
	b.started.Add(1)
	<-b.release
	return []net.IPAddr{{IP: net.ParseIP("8.8.4.4")}}, nil
}

func (b *blockedSiteDNS) LookupTXT(context.Context, string) ([]string, error) { return nil, nil }

func newBlockedSiteDNSCache(resolver *blockedSiteDNS) *siteDNSCache {
	cache := newSiteDNSCache(resolver)
	cache.interfaceAddrs = func() ([]net.Addr, error) { return nil, nil }
	return cache
}

func waitForSiteDNS(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestSiteDNSFlightsStayBoundedUnderConcurrentFreshRequests(t *testing.T) {
	resolver := newBlockedSiteDNS()
	cache := newBlockedSiteDNSCache(resolver)
	const requests = 3 * siteDNSFlightCapacity
	baseGoroutines := runtime.NumGoroutine()

	reports := make(chan siteDNSReport, requests)
	var wg sync.WaitGroup
	for i := range requests {
		wg.Add(1)
		go func() {
			defer wg.Done()
			reports <- cache.report(context.Background(), fmt.Sprintf("site-%d.example", i), nil, true)
		}()
	}
	// Every request past the cap is refused at once, before any lookup ends.
	refused := requests - siteDNSFlightCapacity
	waitForSiteDNS(t, "the requests past the cap to be refused", func() bool { return len(reports) >= refused })
	waitForSiteDNS(t, "the capped lookups to start", func() bool { return resolver.started.Load() == siteDNSFlightCapacity })
	for range refused {
		if report := <-reports; report.Error != "busy" {
			t.Fatalf("a request past the cap got error %q, want busy", report.Error)
		}
	}

	cache.mu.Lock()
	flights, entries := len(cache.flights), len(cache.entries)
	cache.mu.Unlock()
	if flights != siteDNSFlightCapacity || entries > siteDNSCacheCapacity {
		t.Fatalf("%d flights and %d cache entries, want %d and at most %d", flights, entries, siteDNSFlightCapacity, siteDNSCacheCapacity)
	}
	// One goroutine for each waiting request and one for each flight; the
	// refused requests have already gone.
	if extra := runtime.NumGoroutine() - baseGoroutines; extra > 2*siteDNSFlightCapacity+64 {
		t.Fatalf("%d goroutines beyond the %d before the requests, over the bound for %d flights", extra, baseGoroutines, siteDNSFlightCapacity)
	}

	close(resolver.release)
	wg.Wait()
	for range siteDNSFlightCapacity {
		if report := <-reports; report.Error != "" || report.Cached || len(report.A) != 1 {
			t.Fatalf("a capped refresh answered %#v", report)
		}
	}
	cache.mu.Lock()
	flights = len(cache.flights)
	cache.mu.Unlock()
	if flights != 0 {
		t.Fatalf("%d flights left after every refresh finished", flights)
	}
}

func TestSiteDNSCancelledJoinerLeavesAtOnceAndLeaderCompletes(t *testing.T) {
	resolver := newBlockedSiteDNS()
	cache := newBlockedSiteDNSCache(resolver)
	const domain = "joined.example"

	leader := make(chan siteDNSReport, 1)
	go func() { leader <- cache.report(context.Background(), domain, nil, false) }()
	waitForSiteDNS(t, "the leader's lookup to start", func() bool { return resolver.started.Load() == 1 })

	joinerCtx, cancel := context.WithCancel(context.Background())
	joiner := make(chan siteDNSReport, 1)
	go func() { joiner <- cache.report(joinerCtx, domain, nil, false) }()
	other := make(chan siteDNSReport, 1)
	go func() { other <- cache.report(context.Background(), domain, nil, false) }()
	cancel()
	select {
	case report := <-joiner:
		if report.Error != "other" || report.Domain != domain {
			t.Fatalf("cancelled joiner answered %#v, want its own cancellation", report)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a cancelled joiner stayed with the leader's lookup")
	}
	select {
	case report := <-leader:
		t.Fatalf("the leader finished with its lookup still blocked: %#v", report)
	default:
	}

	close(resolver.release)
	for name, ch := range map[string]chan siteDNSReport{"leader": leader, "other joiner": other} {
		select {
		case report := <-ch:
			if report.Error != "" || len(report.A) != 1 || report.A[0] != "8.8.4.4" {
				t.Fatalf("%s answered %#v, want the completed lookup", name, report)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s never got the lookup's result", name)
		}
	}
	if got := resolver.started.Load(); got != 1 {
		t.Fatalf("%d address lookups, want one shared by every caller", got)
	}
}

func TestSiteDNSCancelledStarterLeavesAtOnceAndJoinerCompletes(t *testing.T) {
	resolver := newBlockedSiteDNS()
	cache := newBlockedSiteDNSCache(resolver)
	const domain = "started.example"

	starterCtx, cancel := context.WithCancel(context.Background())
	starter := make(chan siteDNSReport, 1)
	go func() { starter <- cache.report(starterCtx, domain, nil, true) }()
	waitForSiteDNS(t, "the starter's lookup to start", func() bool { return resolver.started.Load() == 1 })
	joiner := make(chan siteDNSReport, 1)
	go func() { joiner <- cache.report(context.Background(), domain, nil, true) }()

	cancel()
	select {
	case report := <-starter:
		if report.Error != "other" {
			t.Fatalf("cancelled starter answered %#v", report)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the request that started a refresh stayed behind it after its own cancellation")
	}
	close(resolver.release)
	select {
	case report := <-joiner:
		if report.Error != "" || len(report.A) != 1 {
			t.Fatalf("the joiner answered %#v, want the completed lookup", report)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the starter's cancellation stopped the refresh for the joiner")
	}
}
