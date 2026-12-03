package counters

import (
	"context"
	"sync"
	"testing"
	"time"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newClock() *fakeClock { return &fakeClock{t: time.Unix(1_800_000_000/3600*3600+600, 0)} }

func TestCurrentHourNeverInPublicView(t *testing.T) {
	clock := newClock()
	r := newRegistry(clock.now)
	r.Counter(BroadcastsAccepted).Add(5)
	v := r.Public()
	if v.Totals[BroadcastsAccepted] != 0 || v.Last24h[BroadcastsAccepted] != 0 {
		t.Fatalf("current hour leaked: %+v", v)
	}
	clock.advance(time.Hour)
	v = r.Public()
	if v.Totals[BroadcastsAccepted] != 5 || v.Last24h[BroadcastsAccepted] != 5 {
		t.Fatalf("completed hour missing: %+v", v)
	}
	r.Counter(BroadcastsAccepted).Add(3)
	if v = r.Public(); v.Totals[BroadcastsAccepted] != 5 {
		t.Fatalf("new current hour leaked: %+v", v)
	}
	if op := r.Operator().Families[BroadcastsAccepted]; op.Total != 8 || op.CurrentHour != 3 || op.Last24h != 5 {
		t.Fatalf("operator view = %+v", op)
	}
}

func TestLast24hWindowAndHistoryBound(t *testing.T) {
	clock := newClock()
	r := newRegistry(clock.now)
	c := r.Counter(LookupsAnswered)
	for i := 0; i < 60; i++ {
		c.Add(1)
		clock.advance(time.Hour)
	}
	v := r.Public()
	if v.Last24h[LookupsAnswered] != 24 || v.Totals[LookupsAnswered] != 60 {
		t.Fatalf("public = %+v, want 24h=24 total=60", v)
	}
	// Exactly 48 completed buckets are kept; the current hour is empty here.
	hourly := r.Operator().Hourly
	if len(hourly) != HistoryHours {
		t.Fatalf("%d hourly buckets, want exactly %d", len(hourly), HistoryHours)
	}
	for _, h := range hourly {
		if h.Values[LookupsAnswered] != 1 {
			t.Fatalf("bucket %s = %v, want 1", h.Start, h.Values)
		}
	}
}

func TestEarningsAreOperatorOnlyAndBounded(t *testing.T) {
	r := newRegistry(newClock().now)
	r.Earn("direct", 100)
	r.Earn("brc121", 40)
	v := r.Public()
	for name := range v.Totals {
		if len(name) >= len(earningsPrefix) && name[:len(earningsPrefix)] == earningsPrefix {
			t.Fatalf("earnings family %q in the public view", name)
		}
	}
	op := r.Operator()
	if op.Earnings["direct"].Total != 100 || op.Earnings["brc121"].Total != 40 {
		t.Fatalf("earnings = %+v", op.Earnings)
	}
	for i := 0; i < 40; i++ {
		r.Earn("m"+string(rune('a'+i%26))+string(rune('a'+i/26)), 1)
	}
	if n := len(r.Operator().Earnings); n > maxEarningMethods+1 {
		t.Fatalf("%d earnings methods, want a bounded set", n)
	}
}

func TestRegisterIsIdempotentAndPicksUpStoredValues(t *testing.T) {
	dir := t.TempDir()
	clock := newClock()
	r := newRegistry(clock.now)
	if err := r.Open(dir); err != nil {
		t.Fatal(err)
	}
	later := r.Register(Spec{Name: "storage_bytes_served", Public: true})
	if r.Register(Spec{Name: "storage_bytes_served"}) != later {
		t.Fatal("Register is not idempotent")
	}
	later.Add(7)
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	// A restart where the family is not registered yet keeps its history.
	r2 := newRegistry(clock.now)
	if err := r2.Open(dir); err != nil {
		t.Fatal(err)
	}
	if got := r2.Register(Spec{Name: "storage_bytes_served", Public: true}).total.Load(); got != 7 {
		t.Fatalf("late registration total = %d, want 7", got)
	}
	_ = r2.Close()
}

func TestCountersSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	clock := newClock()
	r := newRegistry(clock.now)
	if err := r.Open(dir); err != nil {
		t.Fatal(err)
	}
	r.Start(context.Background())
	r.Counter(BroadcastsAccepted).Add(4)
	r.Earn("direct", 250)
	clock.advance(time.Hour)
	r.Counter(BroadcastsAccepted).Add(2)
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}

	r2 := newRegistry(clock.now)
	if err := r2.Open(dir); err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	op := r2.Operator()
	if f := op.Families[BroadcastsAccepted]; f.Total != 6 || f.CurrentHour != 2 || f.Last24h != 4 {
		t.Fatalf("after restart: %+v", f)
	}
	if op.Earnings["direct"].Total != 250 {
		t.Fatalf("earnings after restart = %+v", op.Earnings)
	}
	r2.Counter(BroadcastsAccepted).Add(1)
	if f := r2.Operator().Families[BroadcastsAccepted]; f.Total != 7 || f.CurrentHour != 3 {
		t.Fatalf("after restart and add: %+v", f)
	}
	// A later hour: the stored current hour becomes a completed bucket.
	clock.advance(time.Hour)
	if v := r2.Public(); v.Totals[BroadcastsAccepted] != 7 || v.Last24h[BroadcastsAccepted] != 7 {
		t.Fatalf("public after rollover = %+v", v)
	}
}

func TestHoursOlderThanTheWindowLeaveTheViews(t *testing.T) {
	dir := t.TempDir()
	clock := newClock()
	r := newRegistry(clock.now)
	if err := r.Open(dir); err != nil {
		t.Fatal(err)
	}
	r.Counter(PaidRequests).Add(1)
	for i := 0; i < 3; i++ {
		if err := r.Flush(); err != nil {
			t.Fatal(err)
		}
	}
	clock.advance(100 * time.Hour)
	if err := r.Flush(); err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	r2 := newRegistry(clock.now)
	if err := r2.Open(dir); err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	f := r2.Operator().Families[PaidRequests]
	if f.Total != 1 || f.Last24h != 0 {
		t.Fatalf("after expiry: %+v", f)
	}
	if n := len(r2.Operator().Hourly); n != 0 {
		t.Fatalf("expired bucket still stored: %d hourly", n)
	}
}

func TestConcurrentAddIsExact(t *testing.T) {
	r := newRegistry(time.Now)
	c := r.Counter(EnvelopesRelayed)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 5000; j++ {
				c.Inc()
			}
		}()
	}
	wg.Wait()
	if got := r.Operator().Families[EnvelopesRelayed].Total; got != 40000 {
		t.Fatalf("total = %d", got)
	}
}

func TestInvalidFamilyNamePanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("no panic for an invalid name")
		}
	}()
	NewRegistry().Register(Spec{Name: "Bad Name"})
}
