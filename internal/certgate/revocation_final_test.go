package certgate

import (
	"context"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/bsv-blockchain/go-sdk/auth/certificates"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

// Fix 4 (D8 rules 3 and 4 as amended): a recorded revocation is final for
// the life of the process, and a recorded outpoint is refused from the
// record with no provider call, on every path.

// R4B BROAD: the real watcher caches its unspent answer from the admission
// for two minutes. After a verified spend reaches the gate through Hint, a
// presentation 30.1 s later is still refused, with no provider call and no
// cached watcher answer able to clear the record.
func TestCachedUnspentAnswerNeverClearsAVerifiedSpend(t *testing.T) {
	for _, mode := range revocationModes {
		t.Run(mode, func(t *testing.T) {
			stub := newClaimStub(t, "", "") // every provider answers unspent
			clock := &stepClock{now: time.Unix(1_800_000_000, 0)}
			gate, f := newRealGate(t, propertyTransactionSource{}, stub, mode, clock,
				func(cfg *spendwatch.Config) { cfg.UnspentTTL = 2 * time.Minute })
			watch := gate.watch.(*spendwatch.Watcher)
			identity := hex.EncodeToString(f.subject.PubKey().Compressed())
			certs := []*certificates.VerifiableCertificate{f.certificate(t, f.subject.PubKey(), f.outpoint)}
			if err := gate.VerifyAny(t.Context(), f.subject.PubKey(), certs); err != nil {
				t.Fatal(err)
			}
			revoked := make(chan struct{}, 1)
			gate.OnRevoke("test", func(string) { revoked <- struct{}{} })
			gate.SetSpendVerifier(func(context.Context, string, string) (int, error) { return 0, nil })
			watch.Hint(f.outpoint.String(), strings.Repeat("ab", 32))
			select {
			case <-revoked:
			case <-time.After(5 * time.Second):
				t.Fatal("the verified spend never revoked the admission")
			}
			calls := stub.count()
			if gate.VerifyAny(t.Context(), f.subject.PubKey(), certs) == nil {
				t.Fatal("the next presentation was admitted")
			}
			clock.advance(UncheckedRetryInterval + 100*time.Millisecond)
			if gate.VerifyAny(t.Context(), f.subject.PubKey(), certs) == nil {
				t.Fatal("a presentation 30.1 s after the spend was admitted from the watcher's cached unspent answer")
			}
			if got := gate.AdmissionState(t.Context(), identity); got != AdmissionRevoked || gate.Admitted(t.Context(), identity) {
				t.Fatalf("30.1 s after the spend: state %v, want revoked", got)
			}
			if !isRecorded(gate, f.outpoint.String()) {
				t.Fatal("the revocation record was cleared")
			}
			if stub.count() != calls {
				t.Fatalf("%d provider calls after the spend, want none", stub.count()-calls)
			}
		})
	}
}

// R4A BROAD 1: with the watch set full, a recorded outpoint stays refused,
// with no provider call, however often it is presented past the interval.
func TestRecordedOutpointWithAFullWatchSetMakesNoProviderCall(t *testing.T) {
	w := newFakeWatcher()
	r := newRecordFixture(t, w)
	w.setResult(true, nil)
	if r.present(t, r.f.subject.PubKey(), r.x) == nil {
		t.Fatal("a spent outpoint was admitted")
	}
	before := w.checkCount()
	r.clock.advance(UncheckedRetryInterval)
	w.mu.Lock()
	w.spent, w.watchErr = false, spendwatch.ErrFull
	w.mu.Unlock()
	for range 2 {
		if r.present(t, r.f.subject.PubKey(), r.x) == nil {
			t.Fatal("a recorded outpoint was admitted with the watch set full")
		}
	}
	if got := r.gate.AdmissionState(t.Context(), r.identity); got != AdmissionRevoked {
		t.Fatalf("state %v, want revoked", got)
	}
	if n := w.checkCount() - before; n != 0 {
		t.Fatalf("%d provider calls for a recorded outpoint, want none", n)
	}
	if !isRecorded(r.gate, r.x.String()) {
		t.Fatal("the revocation record was cleared")
	}
}

// R4A NARROW: a restore of a recorded outpoint after a failed check is
// refused from the record, with no provider call; it never restores the
// claim unchecked.
func TestRestoreAfterAFailedCheckIsRefusedFromTheRecord(t *testing.T) {
	w := newFakeWatcher()
	r := newRecordFixture(t, w)
	w.setResult(true, nil)
	if r.present(t, r.f.subject.PubKey(), r.x) == nil {
		t.Fatal("a spent outpoint was admitted")
	}
	r.clock.advance(UncheckedRetryInterval + time.Second)
	w.setResult(false, errors.New("providers down"))
	if r.present(t, r.f.subject.PubKey(), r.x) == nil {
		t.Fatal("admitted with the provider down")
	}
	before := w.checkCount()
	if err := r.gate.RestoreAdmission(t.Context(), r.identity, r.x.String()); !errors.Is(err, ErrRevoked) {
		t.Fatalf("restore of a recorded outpoint = %v, want ErrRevoked", err)
	}
	if n := w.checkCount() - before; n != 0 {
		t.Fatalf("the restore made %d provider calls, want none", n)
	}
	if r.gate.AdmissionMatches(r.identity, r.x.String()) || cachedOn(r.gate, r.x.String()) != 0 {
		t.Fatal("the restore left an admission or pin of a recorded outpoint")
	}
}

// watchHeldWatcher blocks the first Watch after arm until release is
// closed: a check's unspent result held between its provider slot and its
// cache write.
type watchHeldWatcher struct {
	*fakeWatcher
	armed   atomic.Bool
	once    sync.Once
	reached chan struct{}
	release chan struct{}
}

func (w *watchHeldWatcher) Watch(outpoint, owner string) error {
	if w.armed.Load() {
		held := false
		w.once.Do(func() { held = true })
		if held {
			close(w.reached)
			<-w.release
		}
	}
	return w.fakeWatcher.Watch(outpoint, owner)
}

// R4B NARROW: identity B's unspent result for X, from before X was
// revoked, is held at Watch. X is revoked, the interval passes and A
// presents X again with the provider still saying unspent. A is refused
// from the record, and B's resumed pre-revocation result stores nothing.
func TestDelayedPreRevocationWriterNeverStoresAnAdmission(t *testing.T) {
	w := &watchHeldWatcher{fakeWatcher: newFakeWatcher(), reached: make(chan struct{}), release: make(chan struct{})}
	r := newRecordFixture(t, w)
	if err := r.present(t, r.f.subject.PubKey(), r.x); err != nil {
		t.Fatal(err)
	}
	b, _ := ec.NewPrivateKey()
	bID := hex.EncodeToString(b.PubKey().Compressed())
	w.armed.Store(true)
	done := make(chan error, 1)
	go func() { done <- r.present(t, b.PubKey(), r.x) }()
	<-w.reached
	r.gate.revokeOutpoint(canon(r.x.String()))
	r.clock.advance(UncheckedRetryInterval)
	if r.present(t, r.f.subject.PubKey(), r.x) == nil {
		t.Fatal("A was admitted on a later unspent answer")
	}
	close(w.release)
	if err := <-done; err == nil {
		t.Fatal("B's pre-revocation result stored an admission")
	}
	r.requireNotCurrent(t, "A", r.identity)
	r.requireNotCurrent(t, "B", bID)
	if cachedOn(r.gate, r.x.String()) != 0 {
		t.Fatal("an admission of X was stored")
	}
}

// Fix 3 Q1: a recorded outpoint presented by an identity with no refusal of
// its own, past the interval and with the provider down, is revoked (403
// ERR_CERTIFICATE_REVOKED on a paid route), never unchecked (503), and
// costs no provider call.
func TestRecordedOutpointIsRevokedWhileTheProviderIsDown(t *testing.T) {
	w := newFakeWatcher()
	r := newRecordFixture(t, w)
	w.setResult(true, nil)
	if r.present(t, r.f.subject.PubKey(), r.x) == nil {
		t.Fatal("a spent outpoint was admitted")
	}
	r.clock.advance(UncheckedRetryInterval + time.Second)
	w.setResult(false, errors.New("providers down"))
	before := w.checkCount()
	b, _ := ec.NewPrivateKey()
	bID := hex.EncodeToString(b.PubKey().Compressed())
	if r.present(t, b.PubKey(), r.x) == nil {
		t.Fatal("B was admitted on a recorded outpoint")
	}
	for _, id := range []string{r.identity, bID} {
		if got := r.gate.AdmissionState(t.Context(), id); got != AdmissionRevoked {
			t.Fatalf("%s: state %v, want revoked", id[:8], got)
		}
	}
	if n := w.checkCount() - before; n != 0 {
		t.Fatalf("%d provider calls for a recorded outpoint, want none", n)
	}
}

// cancelWatcher's first Check reaches the provider and then waits for its
// caller to give up; every later one answers from the fakeWatcher.
type cancelWatcher struct {
	*fakeWatcher
	calls   atomic.Int32
	reached chan struct{}
}

func (w *cancelWatcher) Check(ctx context.Context, outpoint string) (bool, string, error) {
	if w.calls.Add(1) == 1 {
		close(w.reached)
		<-ctx.Done()
		return false, "", ctx.Err()
	}
	return w.fakeWatcher.Check(ctx, outpoint)
}

// R4A BROAD 2 (item 2): the provider received the query and its caller gave
// up before the answer. That check counts for the interval like a failed
// one: neither a caller that was waiting for it nor the next presentation
// asks the provider again within UncheckedRetryInterval.
func TestCancelledCheckCountsForTheInterval(t *testing.T) {
	w := &cancelWatcher{fakeWatcher: newFakeWatcher(), reached: make(chan struct{})}
	r := newRecordFixture(t, w)
	certs := []*certificates.VerifiableCertificate{r.f.certificate(t, r.f.subject.PubKey(), r.x)}
	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() { first <- r.gate.VerifyAny(ctx, r.f.subject.PubKey(), certs) }()
	<-w.reached
	waiter := make(chan error, 1)
	go func() { waiter <- r.gate.VerifyAny(context.Background(), r.f.subject.PubKey(), certs) }()
	time.Sleep(50 * time.Millisecond) // let the waiter reach the shared check
	cancel()
	if <-first == nil {
		t.Fatal("the cancelled caller was admitted")
	}
	if <-waiter == nil {
		t.Fatal("the waiting caller was admitted without a check")
	}
	r.clock.advance(UncheckedRetryInterval - time.Second)
	if r.present(t, r.f.subject.PubKey(), r.x) == nil {
		t.Fatal("the next presentation in the interval was admitted without a check")
	}
	if n := w.calls.Load(); n != 1 {
		t.Fatalf("%d provider queries in one interval, want exactly 1", n)
	}
	r.clock.advance(time.Second)
	if err := r.present(t, r.f.subject.PubKey(), r.x); err != nil {
		t.Fatalf("the first presentation after the interval: %v", err)
	}
	if n := w.calls.Load(); n != 2 {
		t.Fatalf("%d provider queries after the interval, want 2", n)
	}
}
