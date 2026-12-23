package certgate

import (
	"context"
	"encoding/hex"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/auth/certificates"
)

// Item 1: during one outage interval a fresh presentation (VerifyAny) and
// AdmissionState together make exactly one provider check of a certificate,
// whichever asks first; the next interval allows one more.
func TestOneProviderCheckPerCertificatePerOutageInterval(t *testing.T) {
	f := newCertFixture(t)
	identity := hex.EncodeToString(f.subject.PubKey().Compressed())
	certs := []*certificates.VerifiableCertificate{f.certificate(t, f.subject.PubKey(), f.outpoint)}
	w := newFakeWatcher()
	gate, clock := clockedGate(t, f, w)
	w.setResult(false, errors.New("providers down"))
	present := func() error { return gate.VerifyAny(t.Context(), f.subject.PubKey(), certs) }
	state := func() AdmissionState { return gate.AdmissionState(t.Context(), identity) }
	requireChecks := func(step string, want int) {
		t.Helper()
		if got := w.checkCount(); got != want {
			t.Fatalf("%s: %d provider checks, want %d", step, got, want)
		}
	}

	// The interval opens with a fresh presentation.
	if present() == nil {
		t.Fatal("strict mode admitted an unchecked certificate")
	}
	requireChecks("first presentation", 1)
	if got := state(); got != AdmissionUnchecked {
		t.Fatalf("state after the failed check = %v", got)
	}
	if present() == nil {
		t.Fatal("a second presentation admitted while the provider is down")
	}
	clock.advance(UncheckedRetryInterval - time.Second)
	if got := state(); got != AdmissionUnchecked || present() == nil {
		t.Fatalf("late in the interval: state %v", got)
	}
	requireChecks("one outage interval, both callers", 1)

	// The next interval opens with AdmissionState; a presentation in it
	// makes no second check.
	clock.advance(time.Second)
	if got := state(); got != AdmissionUnchecked {
		t.Fatalf("second interval: state %v", got)
	}
	if present() == nil {
		t.Fatal("a presentation admitted while the provider is down")
	}
	requireChecks("second interval", 2)

	// Once the provider answers, the first caller after the interval admits.
	w.setResult(false, nil)
	clock.advance(UncheckedRetryInterval)
	if err := present(); err != nil {
		t.Fatalf("presentation after recovery: %v", err)
	}
	if got := state(); got != AdmissionCurrent {
		t.Fatalf("state after recovery = %v", got)
	}
	requireChecks("after recovery", 3)
	if errs := gate.Stats()["certgate_check_errors"]; errs != 2 {
		t.Fatalf("check errors = %d, want 2 (one per check made)", errs)
	}
}

// Item 1: concurrent fresh presentations and due-admission rechecks of one
// certificate make one provider call between them, and share its answer.
func TestConcurrentCallersShareOneProviderCheck(t *testing.T) {
	f := newCertFixture(t)
	identity := hex.EncodeToString(f.subject.PubKey().Compressed())
	certs := []*certificates.VerifiableCertificate{f.certificate(t, f.subject.PubKey(), f.outpoint)}
	fake := newFakeWatcher()
	w := &blockingWatcher{fakeWatcher: fake, release: make(chan struct{})}
	clock := &testClock{now: time.Unix(1_800_000_000, 0)}
	gate, err := New(Config{Certifiers: []string{hex.EncodeToString(f.certifier.PubKey().Compressed())}, Types: []string{f.typ},
		RevocationCheck: "strict", Recheck: time.Hour, Watcher: w, Now: clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	close(w.release)
	if err := gate.VerifyAny(t.Context(), f.subject.PubKey(), certs); err != nil {
		t.Fatal(err)
	}
	clock.advance(2 * time.Hour) // the admission is due for its recheck
	release := make(chan struct{})
	var once sync.Once
	open := func() { once.Do(func() { close(release) }) }
	t.Cleanup(open)
	w.release = release
	w.calls.Store(0)

	const callers = 8
	results := make(chan bool, callers)
	var started sync.WaitGroup
	started.Add(callers)
	for i := range callers {
		go func() {
			started.Done()
			if i%2 == 0 {
				results <- gate.VerifyAny(context.Background(), f.subject.PubKey(), certs) == nil
			} else {
				results <- gate.Admitted(context.Background(), identity)
			}
		}()
	}
	started.Wait()
	time.Sleep(100 * time.Millisecond) // let every caller reach the provider check
	open()
	for range callers {
		select {
		case ok := <-results:
			if !ok {
				t.Fatal("a caller sharing the unspent answer was not admitted")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("a caller did not answer")
		}
	}
	if calls := w.calls.Load(); calls != 1 {
		t.Fatalf("%d concurrent callers made %d provider calls, want 1", callers, calls)
	}
}

// revokingWatcher takes its answer, then runs during (once) before it
// returns that answer: a check result that started before a revocation was
// recorded.
type revokingWatcher struct {
	*fakeWatcher
	mu     sync.Mutex
	during func()
}

func (w *revokingWatcher) Check(ctx context.Context, outpoint string) (bool, string, error) {
	spent, _, err := w.fakeWatcher.Check(ctx, outpoint)
	w.mu.Lock()
	during := w.during
	w.during = nil
	w.mu.Unlock()
	if during != nil {
		during()
	}
	return spent, "", err
}

// Item 2: a check that started before a revocation was recorded never
// writes an admission back. Revoked inside the check, the identity is
// revoked on that request, on the next one and 15 minutes later while the
// outpoint stays spent.
func TestOlderCheckNeverUndoesARecordedRevocation(t *testing.T) {
	f := newCertFixture(t)
	identity := hex.EncodeToString(f.subject.PubKey().Compressed())
	certs := []*certificates.VerifiableCertificate{f.certificate(t, f.subject.PubKey(), f.outpoint)}
	outpoint := f.outpoint.String()
	setup := func(t *testing.T) (*Gate, *revokingWatcher, *testClock) {
		w := &revokingWatcher{fakeWatcher: newFakeWatcher()}
		clock := &testClock{now: time.Unix(1_800_000_000, 0)}
		gate, err := New(Config{Certifiers: []string{hex.EncodeToString(f.certifier.PubKey().Compressed())}, Types: []string{f.typ},
			RevocationCheck: "strict", Recheck: time.Hour, Watcher: w, Now: clock.Now})
		if err != nil {
			t.Fatal(err)
		}
		return gate, w, clock
	}
	revokeDuring := func(t *testing.T, gate *Gate, w *revokingWatcher) *AdmissionState {
		inside := new(AdmissionState)
		w.mu.Lock()
		w.during = func() {
			w.setResult(true, nil) // the outpoint stays spent from now on
			gate.revokeOutpoint(outpoint)
			*inside = gate.AdmissionState(context.Background(), identity)
		}
		w.mu.Unlock()
		return inside
	}
	requireRevoked := func(t *testing.T, gate *Gate, clock *testClock, inside *AdmissionState) {
		t.Helper()
		if *inside != AdmissionRevoked {
			t.Fatalf("inside the check: state %v, want revoked", *inside)
		}
		if got := gate.AdmissionState(t.Context(), identity); got != AdmissionRevoked || gate.Admitted(t.Context(), identity) {
			t.Fatalf("next request: state %v, want revoked", got)
		}
		clock.advance(outcomeLifetime)
		if got := gate.AdmissionState(t.Context(), identity); got != AdmissionRevoked || gate.Admitted(t.Context(), identity) {
			t.Fatalf("15 minutes on, outpoint still spent: state %v, want revoked", got)
		}
	}

	t.Run("due admission recheck", func(t *testing.T) {
		gate, w, clock := setup(t)
		if err := gate.VerifyAny(t.Context(), f.subject.PubKey(), certs); err != nil {
			t.Fatal(err)
		}
		clock.advance(2 * time.Hour) // the admission expires
		inside := revokeDuring(t, gate, w)
		if got := gate.AdmissionState(t.Context(), identity); got != AdmissionRevoked {
			t.Fatalf("the request whose check saw the revocation: state %v, want revoked", got)
		}
		requireRevoked(t, gate, clock, inside)
	})

	t.Run("unchecked record recheck", func(t *testing.T) {
		gate, w, clock := setup(t)
		if err := gate.VerifyAny(t.Context(), f.subject.PubKey(), certs); err != nil {
			t.Fatal(err)
		}
		clock.advance(2 * time.Hour)
		w.setResult(false, errors.New("providers down"))
		if got := gate.AdmissionState(t.Context(), identity); got != AdmissionUnchecked {
			t.Fatalf("failed recheck: state %v", got)
		}
		w.setResult(false, nil)
		clock.advance(UncheckedRetryInterval)
		inside := revokeDuring(t, gate, w)
		if got := gate.AdmissionState(t.Context(), identity); got != AdmissionRevoked {
			t.Fatalf("the retried check that saw the revocation: state %v, want revoked", got)
		}
		requireRevoked(t, gate, clock, inside)
	})

	t.Run("fresh presentation", func(t *testing.T) {
		gate, w, clock := setup(t)
		if err := gate.VerifyAny(t.Context(), f.subject.PubKey(), certs); err != nil {
			t.Fatal(err)
		}
		clock.advance(2 * time.Hour)
		inside := revokeDuring(t, gate, w)
		if err := gate.VerifyAny(t.Context(), f.subject.PubKey(), certs); err == nil {
			t.Fatal("a presentation whose check saw the revocation was admitted")
		}
		requireRevoked(t, gate, clock, inside)
	})
}

// Item 3: a private-home pin keeps its claim through a revocation check that
// cannot be made, but AdmissionState (the paid-route decision) does not
// count it: the identity is unchecked until a check is made.
func TestPinKeepsItsClaimButIsNotCurrentForAdmissionState(t *testing.T) {
	f := newCertFixture(t)
	identity := hex.EncodeToString(f.subject.PubKey().Compressed())
	w := newFakeWatcher()
	gate, clock := clockedGate(t, f, w)
	if err := gate.Verify(t.Context(), f.subject.PubKey(), f.certificate(t, f.subject.PubKey(), f.outpoint)); err != nil {
		t.Fatal(err)
	}
	if _, err := gate.PinAdmission(identity, f.outpoint.String()); err != nil {
		t.Fatal(err)
	}
	clock.advance(2 * time.Hour)
	w.setResult(false, errors.New("providers down"))
	if got := gate.AdmissionState(t.Context(), identity); got != AdmissionUnchecked {
		t.Fatalf("pinned, expired, provider down: state %v, want unchecked", got)
	}
	if !gate.Admitted(t.Context(), identity) {
		t.Fatal("the pin lost its claim")
	}
	if got := gate.AdmissionState(t.Context(), identity); got != AdmissionUnchecked {
		t.Fatalf("pinned and held unchecked: state %v, want unchecked", got)
	}
	if checks := w.checkCount(); checks != 2 {
		t.Fatalf("%d provider checks, want 2 (the first verification and one failed recheck)", checks)
	}
	w.setResult(false, nil)
	clock.advance(UncheckedRetryInterval)
	if got := gate.AdmissionState(t.Context(), identity); got != AdmissionCurrent {
		t.Fatalf("after the check is made again: state %v, want current", got)
	}
}
