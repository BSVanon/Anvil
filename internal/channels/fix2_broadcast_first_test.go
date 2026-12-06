package channels

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// orderLog records the order of broadcasts and proof fetches.
type orderLog struct {
	mu    sync.Mutex
	calls []string
}

func (l *orderLog) add(call string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls = append(l.calls, call)
}

func (l *orderLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.calls...)
}

type loggingBroadcaster struct {
	*fakeBroadcaster
	log *orderLog
}

func (b loggingBroadcaster) BroadcastClose(raw []byte) error {
	b.log.add("broadcast")
	return b.fakeBroadcaster.BroadcastClose(raw)
}

// slowProofs logs each fetch and holds it until release is closed.
type slowProofs struct {
	*testProofs
	log     *orderLog
	release chan struct{}
}

func (p *slowProofs) FetchBEEF(txid string) ([]byte, string, error) {
	p.log.add("fetch")
	<-p.release
	return p.testProofs.FetchBEEF(txid)
}

// cloneDueChannels adds n more channels with the fixture channel's accepted
// update, each under its own id, so one pass sees n+1 due channels.
func cloneDueChannels(t *testing.T, f *channelFixture, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		record, _ := f.store.Get(f.channelID)
		record.ChannelID = strings.Repeat(fmt.Sprintf("%02x", 0x40+i), 32)
		if err := f.store.Insert(record); err != nil {
			t.Fatal(err)
		}
	}
}

// K2 (the review's probe): a due close is broadcast from its stored bytes
// before any proof lookup; the lookup comes only in a later pass.
func TestDueCloseIsBroadcastBeforeAnyProofLookup(t *testing.T) {
	f, _, _, _ := scheduledFixture(t)
	log := &orderLog{}
	proofs := &slowProofs{testProofs: f.proofs, log: log, release: make(chan struct{})}
	close(proofs.release)
	f.service.proofs = proofs
	scheduler := NewScheduler(f.service, loggingBroadcaster{&fakeBroadcaster{}, log}, SchedulerOptions{})
	f.accept(1, 100)
	f.chain.height = 140
	scheduler.Pass(f.ctx)
	if got := log.snapshot(); len(got) != 1 || got[0] != "broadcast" {
		t.Fatalf("first pass at the due height made %v, want [broadcast]", got)
	}
	scheduler.Pass(f.ctx)
	if got := log.snapshot(); len(got) != 2 || got[0] != "broadcast" || got[1] != "fetch" {
		t.Fatalf("second pass made %v, want [broadcast fetch]", got)
	}
}

// K2: many due channels and a slow fetcher; every close is broadcast within
// the one pass, none waits for a lookup.
func TestManyDueClosesAllBroadcastWithinOnePassOnASlowFetcher(t *testing.T) {
	f, _, _, _ := scheduledFixture(t)
	log := &orderLog{}
	proofs := &slowProofs{testProofs: f.proofs, log: log, release: make(chan struct{})}
	f.service.proofs = proofs
	broadcaster := &fakeBroadcaster{}
	scheduler := NewScheduler(f.service, broadcaster, SchedulerOptions{})
	f.accept(1, 100)
	cloneDueChannels(t, f, 4)
	f.chain.height = 140
	passed := make(chan struct{})
	go func() {
		scheduler.Pass(f.ctx)
		close(passed)
	}()
	deadline := time.After(3 * time.Second)
	for broadcaster.count() < 5 {
		select {
		case <-deadline:
			close(proofs.release)
			t.Fatalf("only %d of 5 due closes were broadcast while the fetcher was slow", broadcaster.count())
		case <-time.After(10 * time.Millisecond):
		}
	}
	close(proofs.release)
	<-passed
}

// K2: a confirmation lookup that hangs is cut at the lookup deadline, so the
// pass (and a close waiting behind it) is held no longer than that.
func TestHungConfirmationLookupIsCutAtTheDeadline(t *testing.T) {
	f, _, _, _ := scheduledFixture(t)
	log := &orderLog{}
	proofs := &slowProofs{testProofs: f.proofs, log: log, release: make(chan struct{})}
	defer close(proofs.release)
	f.service.proofs = proofs
	f.service.lookupDeadline = 50 * time.Millisecond
	scheduler := NewScheduler(f.service, &fakeBroadcaster{}, SchedulerOptions{})
	f.accept(1, 100)
	f.chain.height = 140
	scheduler.Pass(f.ctx) // the broadcast
	passed := make(chan struct{})
	go func() {
		scheduler.Pass(f.ctx) // the lookup, which hangs
		close(passed)
	}()
	select {
	case <-passed:
	case <-time.After(3 * time.Second):
		t.Fatal("a hung proof lookup held the pass past its deadline")
	}
}
