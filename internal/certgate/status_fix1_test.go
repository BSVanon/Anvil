package certgate

import (
	"context"
	"encoding/hex"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// testClock is a settable gate clock.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func clockedGate(t *testing.T, f certFixture, w *fakeWatcher) (*Gate, *testClock) {
	t.Helper()
	clock := &testClock{now: time.Unix(1_800_000_000, 0)}
	return f.gate(t, w, func(cfg *Config) { cfg.Now = clock.Now }), clock
}

// Admitted reads only the identity's own entries: the index follows every
// admission in and out.
func TestAdmittedReadsTheIdentityIndex(t *testing.T) {
	f := newCertFixture(t)
	w := newFakeWatcher()
	gate := f.gate(t, w, nil)
	identity := hex.EncodeToString(f.subject.PubKey().Compressed())
	other, _ := ec.NewPrivateKey()
	otherID := hex.EncodeToString(other.PubKey().Compressed())
	otherOutpoint := &transaction.Outpoint{Txid: chainhash.HashH([]byte("other revocation")), Index: 0}
	if err := gate.Verify(t.Context(), f.subject.PubKey(), f.certificate(t, f.subject.PubKey(), f.outpoint)); err != nil {
		t.Fatal(err)
	}
	if err := gate.Verify(t.Context(), other.PubKey(), f.certificate(t, other.PubKey(), otherOutpoint)); err != nil {
		t.Fatal(err)
	}
	gate.mu.Lock()
	indexed, otherIndexed := len(gate.byIdentity[identity]), len(gate.byIdentity[otherID])
	gate.mu.Unlock()
	if indexed != 1 || otherIndexed != 1 || !gate.Admitted(t.Context(), identity) || !gate.Admitted(t.Context(), otherID) {
		t.Fatalf("index after two admissions: %d/%d", indexed, otherIndexed)
	}
	gate.revokeOutpoint(f.outpoint.String())
	gate.mu.Lock()
	_, stillIndexed := gate.byIdentity[identity]
	otherIndexed = len(gate.byIdentity[otherID])
	gate.mu.Unlock()
	if stillIndexed || otherIndexed != 1 || gate.Admitted(t.Context(), identity) || !gate.Admitted(t.Context(), otherID) {
		t.Fatalf("index after a revocation: revoked identity indexed=%v, other %d", stillIndexed, otherIndexed)
	}
}

// blockingWatcher holds every Check until released and counts them.
type blockingWatcher struct {
	*fakeWatcher
	release chan struct{}
	calls   atomic.Int32
}

func (w *blockingWatcher) Check(ctx context.Context, outpoint string) (bool, string, error) {
	w.calls.Add(1)
	<-w.release
	return w.fakeWatcher.Check(ctx, outpoint)
}

// In the unchecked state concurrent requests make exactly one provider
// call; every other one is answered unchecked (fail closed) at once.
func TestUncheckedRecheckIsOnePerCertificate(t *testing.T) {
	f := newCertFixture(t)
	fake := newFakeWatcher()
	fake.setResult(false, errors.New("providers down"))
	w := &blockingWatcher{fakeWatcher: fake, release: make(chan struct{})}
	clock := &testClock{now: time.Unix(1_800_000_000, 0)}
	cfg := Config{Certifiers: []string{hex.EncodeToString(f.certifier.PubKey().Compressed())}, Types: []string{f.typ},
		RevocationCheck: "strict", Recheck: time.Hour, Watcher: w, Now: clock.Now}
	gate, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	identity := hex.EncodeToString(f.subject.PubKey().Compressed())
	close(w.release)
	if err := gate.Verify(t.Context(), f.subject.PubKey(), f.certificate(t, f.subject.PubKey(), f.outpoint)); err == nil {
		t.Fatal("strict mode admitted an unchecked certificate")
	}
	w.calls.Store(0)
	if got := gate.AdmissionState(t.Context(), identity); got != AdmissionUnchecked || w.calls.Load() != 0 {
		t.Fatalf("inside the interval: state %v after %d provider calls", got, w.calls.Load())
	}
	release := make(chan struct{})
	var releaseOnce sync.Once
	open := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(open) // never leave a caller blocked
	w.release = release
	clock.advance(UncheckedRetryInterval)
	fake.setResult(false, nil)

	const callers = 16
	states := make(chan AdmissionState, callers)
	var started sync.WaitGroup
	started.Add(callers)
	for range callers {
		go func() {
			started.Done()
			states <- gate.AdmissionState(context.Background(), identity)
		}()
	}
	started.Wait()
	for got := 0; got < callers-1; got++ {
		select {
		case state := <-states:
			if state != AdmissionUnchecked {
				t.Fatalf("a caller during the check got %v, want unchecked", state)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("only %d callers answered while the one check was held", got)
		}
	}
	open()
	if state := <-states; state != AdmissionCurrent {
		t.Fatalf("the checking caller got %v, want current", state)
	}
	if calls := w.calls.Load(); calls != 1 {
		t.Fatalf("%d concurrent callers made %d provider calls, want 1", callers, calls)
	}
}

// A recorded refusal has a fixed lifetime: an unchecked one is then dropped
// without a provider call. Fix 4: a revoked one stays revoked from the
// revocation record, with no provider call, whatever the provider says.
func TestRecordedRefusalIsDerivedAgainAfterItsLifetime(t *testing.T) {
	f := newCertFixture(t)
	identity := hex.EncodeToString(f.subject.PubKey().Compressed())
	cert := f.certificate(t, f.subject.PubKey(), f.outpoint)

	t.Run("unchecked is dropped", func(t *testing.T) {
		w := newFakeWatcher()
		gate, clock := clockedGate(t, f, w)
		w.setResult(false, errors.New("providers down"))
		_ = gate.Verify(t.Context(), f.subject.PubKey(), cert)
		clock.advance(outcomeLifetime)
		before := w.checkCount()
		if got := gate.AdmissionState(t.Context(), identity); got != AdmissionMissing || w.checkCount() != before {
			t.Fatalf("expired unchecked record: state %v after %d provider calls", got, w.checkCount()-before)
		}
	})

	t.Run("revoked stays revoked while spent", func(t *testing.T) {
		w := newFakeWatcher()
		gate, clock := clockedGate(t, f, w)
		w.setResult(true, nil)
		_ = gate.Verify(t.Context(), f.subject.PubKey(), cert)
		before := w.checkCount()
		if got := gate.AdmissionState(t.Context(), identity); got != AdmissionRevoked || w.checkCount() != before {
			t.Fatalf("live revoked record: state %v after %d provider calls", got, w.checkCount()-before)
		}
		clock.advance(outcomeLifetime)
		if got := gate.AdmissionState(t.Context(), identity); got != AdmissionRevoked || w.checkCount() != before {
			t.Fatalf("expired revoked record, outpoint spent: state %v after %d provider calls, want revoked after none",
				got, w.checkCount()-before)
		}
		if gate.Admitted(t.Context(), identity) {
			t.Fatal("a spent revocation outpoint admitted on its re-check")
		}
		w.setResult(false, errors.New("providers down"))
		clock.advance(outcomeLifetime)
		if got := gate.AdmissionState(t.Context(), identity); got != AdmissionRevoked {
			t.Fatalf("a failed re-check of a revocation: state %v, want revoked", got)
		}
	})

	t.Run("revoked is never forgotten into an admission", func(t *testing.T) {
		w := newFakeWatcher()
		gate, clock := clockedGate(t, f, w)
		w.setResult(true, nil)
		_ = gate.Verify(t.Context(), f.subject.PubKey(), cert)
		w.setResult(false, nil)
		clock.advance(outcomeLifetime)
		if got := gate.AdmissionState(t.Context(), identity); got != AdmissionRevoked {
			t.Fatalf("expired revoked record, outpoint no longer spent: state %v, want revoked (the record is final)", got)
		}
		if gate.Admitted(t.Context(), identity) {
			t.Fatal("a re-checked revocation admitted the identity")
		}
	})
}

// Readiness follows what revocation_check needs: a spend watcher that can
// revoke in both modes, and in strict mode a provider that answered.
func TestReadinessFollowsTheRevocationSources(t *testing.T) {
	f := newCertFixture(t)
	verifier := func(context.Context, string, string) (int, error) { return 0, nil }
	for _, mode := range []string{"strict", "lazy"} {
		t.Run(mode, func(t *testing.T) {
			w := newFakeWatcher()
			gate := f.gate(t, w, func(cfg *Config) { cfg.RevocationCheck = mode })
			if gate.Readiness().Ready() {
				t.Fatal("ready with no spend verifier: a watched spend could never revoke")
			}
			gate.SetSpendVerifier(verifier)
			if got := gate.Readiness(); !got.Ready() || !got.SpendWatcher || !got.Provider {
				t.Fatalf("ready before any check = %+v", got)
			}
			w.setResult(false, errors.New("providers down"))
			_ = gate.Verify(t.Context(), f.subject.PubKey(), f.certificate(t, f.subject.PubKey(), f.outpoint))
			if got := gate.Readiness(); got.Provider || got.Ready() != (mode == "lazy") {
				t.Fatalf("after a failed provider check = %+v, ready %v", got, got.Ready())
			}
			w.setResult(false, nil)
			w.mu.Lock()
			w.watchErr = errors.New("watch list full")
			w.mu.Unlock()
			other, _ := ec.NewPrivateKey()
			outpoint := &transaction.Outpoint{Txid: chainhash.HashH([]byte("ready other")), Index: 0}
			_ = gate.Verify(t.Context(), other.PubKey(), f.certificate(t, other.PubKey(), outpoint))
			if got := gate.Readiness(); !got.Provider || got.SpendWatcher || got.Ready() {
				t.Fatalf("after a failed spend-watch registration = %+v", got)
			}
		})
	}
}
