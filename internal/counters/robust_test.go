package counters

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

func within(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { fn(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("%s blocked", what)
	}
}

// Add takes no lock: with the registry lock and the flush lock both held, a
// clock that steps back two hours and then forward still counts, and the
// backward steps count into the current bucket.
func TestAddNeverBlocksOnLocksOrClockSteps(t *testing.T) {
	clock := newClock()
	r := newRegistry(clock.now)
	c := r.Counter(BroadcastsAccepted)
	c.Add(1)
	r.mu.Lock()
	r.flushMu.Lock()
	within(t, "Add with the locks held", func() {
		clock.advance(-2 * time.Hour)
		c.Add(1)
		clock.advance(3 * time.Hour) // forward past the original hour
		c.Add(1)
	})
	r.flushMu.Unlock()
	r.mu.Unlock()
	op := r.Operator().Families[BroadcastsAccepted]
	if op.Total != 3 || op.CurrentHour != 1 || op.Last24h != 2 {
		t.Fatalf("after the clock steps: %+v (the backward Add must land in the then-current bucket)", op)
	}
	if v := r.Public(); v.Totals[BroadcastsAccepted] != 2 {
		t.Fatalf("public totals = %v, want 2 (the step back must not touch a completed hour)", v.Totals)
	}
}

func TestEarnCapSurvivesReopenAndNeverPanics(t *testing.T) {
	dir := t.TempDir()
	clock := newClock()
	methods := func(r *Registry) int {
		n := 0
		for m := range r.Operator().Earnings {
			if m != otherMethod {
				n++
			}
		}
		return n
	}
	var r *Registry
	for round := 0; round < 3; round++ {
		r = newRegistry(clock.now)
		if err := r.Open(dir); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 10; i++ {
			r.Earn("m"+string(rune('a'+round))+string(rune('a'+i)), 1)
		}
		if got := methods(r); got > maxEarningMethods {
			t.Fatalf("round %d: %d methods, cap is %d", round, got, maxEarningMethods)
		}
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
	}
	r = newRegistry(clock.now)
	if err := r.Open(dir); err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	op := r.Operator()
	if methods(r) != maxEarningMethods || op.Earnings[otherMethod].Total != 14 {
		t.Fatalf("methods=%d other=%d, want %d methods and 14 in other", methods(r), op.Earnings[otherMethod].Total, maxEarningMethods)
	}
	long := strings.Repeat("x", 60)
	for _, bad := range []string{long, "", "Bad Name", "a b", "é", strings.Repeat("y", 51)} {
		within(t, "Earn("+bad+")", func() { r.Earn(bad, 5) })
	}
	if got := r.Operator().Earnings[otherMethod].Total; got != 14+5*6 {
		t.Fatalf("other = %d, want %d", got, 14+5*6)
	}
}

func TestEarnFirstUseIsRaceFree(t *testing.T) {
	r := newRegistry(newClock().now)
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				r.Earn("m"+string(rune('a'+(i+j)%20)), 1)
			}
		}(i)
	}
	wg.Wait()
	op := r.Operator()
	var sum uint64
	named := 0
	for m, e := range op.Earnings {
		sum += e.Total
		if m != otherMethod {
			named++
		}
	}
	if named != maxEarningMethods || sum != 32*20 {
		t.Fatalf("named=%d sum=%d, want %d named methods and %d sats", named, sum, maxEarningMethods, 32*20)
	}
	if r.methods != maxEarningMethods {
		t.Fatalf("methods counter = %d, want %d", r.methods, maxEarningMethods)
	}
}

func TestRegisterNeverMakesEarningsPublic(t *testing.T) {
	r := newRegistry(newClock().now)
	c := r.Register(Spec{Name: "earnings_sats.sneaky", Public: true})
	c.Add(3)
	if _, ok := r.Public().Totals["earnings_sats.sneaky"]; ok {
		t.Fatal("an earnings family reached the public view")
	}
	if r.Operator().Earnings["sneaky"].Total != 3 {
		t.Fatal("the operator view lost it")
	}
}

// A clock that is wrong at one boot never costs history: boot 72 hours
// ahead, count, stop, boot with the right clock, and the old hours are all
// still there; the hours counted ahead wait until the clock reaches them.
func TestClockAheadBootKeepsHistory(t *testing.T) {
	dir := t.TempDir()
	clock := newClock()
	good := func() *Registry {
		r := newRegistry(clock.now)
		if err := r.Open(dir); err != nil {
			t.Fatal(err)
		}
		return r
	}
	r := good()
	for i := 0; i < 5; i++ {
		r.Counter(LookupsAnswered).Add(2)
		clock.advance(time.Hour)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	right := clock.now()

	clock.t = right.Add(72 * time.Hour)
	r = good()
	if f := r.Operator().Families[LookupsAnswered]; f.Total != 10 {
		t.Fatalf("ahead boot total = %d", f.Total)
	}
	r.Counter(LookupsAnswered).Add(7)
	clock.advance(time.Hour)
	r.Counter(LookupsAnswered).Add(1)
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}

	clock.t = right
	r = good()
	defer r.Close()
	if v := r.Public(); v.Last24h[LookupsAnswered] != 10 || v.Totals[LookupsAnswered] != 10 {
		t.Fatalf("corrected clock: public = %+v, want last_24h and total 10 (hours ahead stay out)", v)
	}
	if f := r.Operator().Families[LookupsAnswered]; f.Total != 18 {
		t.Fatalf("lifetime lost something: %+v", f)
	}
	// The clock reaches the stored future hours: they join, none overwritten.
	clock.advance(72 * time.Hour)
	r.Counter(LookupsAnswered).Add(100)
	op := r.Operator().Families[LookupsAnswered]
	if op.CurrentHour != 107 || op.Last24h != 0 {
		t.Fatalf("future hour was overwritten or lost: %+v, want the stored 7 plus the new 100 in the current hour", op)
	}
}

func TestPersistedFlagAndOneLogPerFailureStreak(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(old)
	oldInterval := flushInterval
	flushInterval = 5 * time.Millisecond
	defer func() { flushInterval = oldInterval }()

	r := newRegistry(newClock().now)
	if r.Operator().Persisted {
		t.Fatal("a registry that was never opened reports persisted")
	}
	if err := r.Open(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if !r.Operator().Persisted {
		t.Fatal("an open registry reports not persisted")
	}
	r.Counter(PaidRequests).Add(1)
	ctx, cancel := context.WithCancel(context.Background())
	r.Start(ctx)
	r.mu.RLock()
	db := r.persist.db
	r.mu.RUnlock()
	_ = db.Close() // the store fails under the flusher
	time.Sleep(150 * time.Millisecond)
	cancel()
	if r.Operator().Persisted {
		t.Fatal("a failing flush still reports persisted")
	}
	if n := strings.Count(logs.String(), "traffic counters are not being saved"); n != 1 {
		t.Fatalf("%d log lines for one failure streak, want 1:\n%s", n, logs.String())
	}
}
