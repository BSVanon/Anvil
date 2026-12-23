package certgate

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/auth/certificates"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// heldWatcher answers every Check from its fakeWatcher, but a Check of hold
// blocks after taking that answer until release is closed: an older check
// result held while other things happen.
type heldWatcher struct {
	*fakeWatcher
	hold    string
	reached chan struct{}
	release chan struct{}
	once    sync.Once
}

func newHeldWatcher(hold string) *heldWatcher {
	return &heldWatcher{fakeWatcher: newFakeWatcher(), hold: hold, reached: make(chan struct{}), release: make(chan struct{})}
}

func (w *heldWatcher) Check(ctx context.Context, outpoint string) (bool, string, error) {
	spent, txid, err := w.fakeWatcher.Check(ctx, outpoint)
	if canon(outpoint) == canon(w.hold) {
		held := false
		w.once.Do(func() { held = true })
		if held {
			close(w.reached)
			<-w.release
		}
	}
	return spent, txid, err
}

// recordFixture is a strict gate over w on a fixed clock, with a second
// certificate outpoint Y.
type recordFixture struct {
	f        certFixture
	gate     *Gate
	clock    *testClock
	identity string
	x, y     *transaction.Outpoint
}

func newRecordFixture(t *testing.T, w SpendWatcher) recordFixture {
	t.Helper()
	f := newCertFixture(t)
	clock := &testClock{now: time.Unix(1_800_000_000, 0)}
	gate, err := New(Config{Certifiers: []string{hex.EncodeToString(f.certifier.PubKey().Compressed())}, Types: []string{f.typ},
		RevocationCheck: "strict", Recheck: time.Hour, Watcher: w, Now: clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	return recordFixture{f: f, gate: gate, clock: clock, identity: hex.EncodeToString(f.subject.PubKey().Compressed()),
		x: f.outpoint, y: &transaction.Outpoint{Txid: chainhash.HashH([]byte("certificate Y")), Index: 0}}
}

func (r recordFixture) present(t *testing.T, subject *ec.PublicKey, outpoint *transaction.Outpoint) error {
	return r.gate.VerifyAny(context.Background(), subject, []*certificates.VerifiableCertificate{r.f.certificate(t, subject, outpoint)})
}

func (r recordFixture) requireNotCurrent(t *testing.T, step, identity string) {
	t.Helper()
	if got := r.gate.AdmissionState(context.Background(), identity); got == AdmissionCurrent {
		t.Fatalf("%s: AdmissionState current, want refused", step)
	}
	if r.gate.Admitted(context.Background(), identity) {
		t.Fatalf("%s: Admitted true, want refused", step)
	}
}

// B1: certificate Y for the same identity fails its check after X was
// revoked. X never becomes current again, neither through the older
// unspent result for X held across the revocation nor through a cached X
// admission masked by a spent presentation.
func TestRevocationOfXSurvivesAFailedCheckOfY(t *testing.T) {
	t.Run("held older result", func(t *testing.T) {
		w := newHeldWatcher("")
		r := newRecordFixture(t, w)
		w.hold = r.x.String()
		done := make(chan error, 1)
		go func() { done <- r.present(t, r.f.subject.PubKey(), r.x) }()
		<-w.reached // X's unspent result is held before its cache write
		r.gate.revokeOutpoint(canon(r.x.String()))
		w.setResult(false, errors.New("providers down"))
		if r.present(t, r.f.subject.PubKey(), r.y) == nil {
			t.Fatal("Y admitted with the provider down")
		}
		close(w.release)
		if err := <-done; err == nil {
			t.Fatal("the held older result for X admitted it")
		}
		r.requireNotCurrent(t, "after X's held result", r.identity)
		w.setResult(false, nil)
		r.clock.advance(time.Second)
		if r.present(t, r.f.subject.PubKey(), r.x) == nil {
			t.Fatal("X admitted again from its record within the interval")
		}
	})
	t.Run("masked cached admission", func(t *testing.T) {
		w := newFakeWatcher()
		r := newRecordFixture(t, w)
		// A current admission of X under another key (a restored claim's).
		if err := r.gate.RestoreAdmission(t.Context(), r.identity, r.x.String()); err != nil {
			t.Fatal(err)
		}
		w.setResult(true, nil)
		if r.present(t, r.f.subject.PubKey(), r.x) == nil {
			t.Fatal("a spent X was admitted")
		}
		w.setResult(false, errors.New("providers down"))
		if r.present(t, r.f.subject.PubKey(), r.y) == nil {
			t.Fatal("Y admitted with the provider down")
		}
		r.requireNotCurrent(t, "after Y's failed check", r.identity)
		if n := cachedOn(r.gate, r.x.String()); n != 0 {
			t.Fatalf("%d admissions of X remain after it was found spent", n)
		}
	})
}

// N2: 10,000 other identities' refusals evict X's identity outcome, but
// not X's revocation record: the older unspent result for X still never
// admits it.
func TestOtherIdentitiesRefusalsDoNotLoseARevocation(t *testing.T) {
	w := newHeldWatcher("")
	r := newRecordFixture(t, w)
	w.setResult(false, errors.New("providers down"))
	if r.present(t, r.f.subject.PubKey(), r.x) == nil {
		t.Fatal("X admitted with the provider down")
	}
	w.setResult(false, nil)
	r.clock.advance(UncheckedRetryInterval)
	w.hold = r.x.String()
	done := make(chan error, 1)
	go func() { done <- r.present(t, r.f.subject.PubKey(), r.x) }()
	<-w.reached // X's unspent result is held before its cache write
	r.gate.revokeOutpoint(canon(r.x.String()))
	for i := range maxAdmissions {
		r.gate.noteOutcome(fmt.Sprintf("%066x", i), AdmissionUnchecked, cacheKey{outpoint: canon(fmt.Sprintf("%064x.0", i))}, true)
	}
	r.gate.mu.Lock()
	_, outcomeKept := r.gate.outcomes[r.identity]
	r.gate.mu.Unlock()
	if outcomeKept {
		t.Fatal("setup: X's identity outcome should have been evicted")
	}
	close(w.release)
	if err := <-done; err == nil {
		t.Fatal("the older result for X admitted it after its outcome was evicted")
	}
	r.requireNotCurrent(t, "after eviction of the outcome", r.identity)
}

// N5: an outpoint X shared by identities A and B, revoked through either,
// refuses both, including B's check of X still pending.
func TestSharedOutpointRevokedThroughEitherIdentityRefusesBoth(t *testing.T) {
	t.Run("B presents X spent", func(t *testing.T) {
		w := newFakeWatcher()
		r := newRecordFixture(t, w)
		b, _ := ec.NewPrivateKey()
		bID := hex.EncodeToString(b.PubKey().Compressed())
		if err := r.present(t, r.f.subject.PubKey(), r.x); err != nil {
			t.Fatal(err)
		}
		w.setResult(true, nil)
		if r.present(t, b.PubKey(), r.x) == nil {
			t.Fatal("B admitted on a spent X")
		}
		r.requireNotCurrent(t, "A after B found X spent", r.identity)
		if got := r.gate.AdmissionState(t.Context(), r.identity); got != AdmissionRevoked {
			t.Fatalf("A: state %v, want revoked", got)
		}
		if got := r.gate.AdmissionState(t.Context(), bID); got != AdmissionRevoked {
			t.Fatalf("B: state %v, want revoked", got)
		}
	})
	t.Run("A revoked while B's first check is pending", func(t *testing.T) {
		w := newHeldWatcher("")
		r := newRecordFixture(t, w)
		b, _ := ec.NewPrivateKey()
		bID := hex.EncodeToString(b.PubKey().Compressed())
		if err := r.present(t, r.f.subject.PubKey(), r.x); err != nil {
			t.Fatal(err)
		}
		w.hold = r.x.String()
		done := make(chan error, 1)
		go func() { done <- r.present(t, b.PubKey(), r.x) }()
		<-w.reached
		r.gate.revokeOutpoint(canon(r.x.String())) // the spend learned through A's watch
		close(w.release)
		if err := <-done; err == nil {
			t.Fatal("B's pending older check admitted X")
		}
		r.requireNotCurrent(t, "A", r.identity)
		r.requireNotCurrent(t, "B", bID)
		if got := r.gate.AdmissionState(t.Context(), bID); got != AdmissionRevoked {
			t.Fatalf("B: state %v, want revoked", got)
		}
	})
}

// N6: a restore that finds the outpoint spent records the revocation and
// removes the earlier admission and pin of it.
func TestSpentRestoreRecordsTheRevocationAndRemovesTheAdmission(t *testing.T) {
	w := newFakeWatcher()
	r := newRecordFixture(t, w)
	outpoint := r.x.String()
	if err := r.gate.RestoreAdmission(t.Context(), r.identity, outpoint); err != nil {
		t.Fatal(err)
	}
	if !r.gate.AdmissionMatches(r.identity, outpoint) {
		t.Fatal("setup: the first restore did not admit and pin")
	}
	w.setResult(true, nil)
	if err := r.gate.RestoreAdmission(t.Context(), r.identity, outpoint); !errors.Is(err, ErrRevoked) {
		t.Fatalf("restore of a spent outpoint = %v, want ErrRevoked", err)
	}
	if r.gate.AdmissionMatches(r.identity, outpoint) {
		t.Fatal("the earlier admission and pin survived a spent restore")
	}
	if got := r.gate.AdmissionState(t.Context(), r.identity); got != AdmissionRevoked {
		t.Fatalf("state after a spent restore %v, want revoked", got)
	}
	w.setResult(false, nil)
	r.clock.advance(time.Second)
	if r.present(t, r.f.subject.PubKey(), r.x) == nil {
		t.Fatal("a presentation within the interval was admitted over the recorded revocation")
	}
}

// Eviction rule: once X's record is evicted at maxRevocations, a check of X
// that started before that eviction stores nothing; one started after it
// admits. Fix 4: the held check starts before X is recorded (a recorded
// outpoint makes no provider check), so only the eviction rule refuses it.
func TestEvictedRevocationRecordRefusesOlderChecks(t *testing.T) {
	w := newHeldWatcher("")
	r := newRecordFixture(t, w)
	w.hold = r.x.String()
	done := make(chan error, 1)
	go func() { done <- r.present(t, r.f.subject.PubKey(), r.x) }()
	<-w.reached // the provider says unspent, and the answer is held
	r.gate.revokeOutpoint(canon(r.x.String()))
	for i := range maxRevocations {
		r.gate.revokeOutpoint(canon(fmt.Sprintf("%064x.1", i)))
	}
	if isRecorded(r.gate, r.x.String()) || recordedLen(r.gate) != maxRevocations {
		t.Fatalf("setup: X recorded=%v, record size %d, want X evicted at %d", isRecorded(r.gate, r.x.String()), recordedLen(r.gate), maxRevocations)
	}
	close(w.release)
	if err := <-done; err == nil {
		t.Fatal("a check that started before the eviction stored an admission")
	}
	if r.gate.Admitted(t.Context(), r.identity) || cachedOn(r.gate, r.x.String()) != 0 {
		t.Fatal("the stale check left an admission of X")
	}
	if err := r.present(t, r.f.subject.PubKey(), r.x); err != nil {
		t.Fatalf("a check that started after the eviction: %v", err)
	}
}
