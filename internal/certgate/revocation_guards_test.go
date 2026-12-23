package certgate

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

// Fix 4 (D8 rules 3 and 4 as amended): a certificate whose outpoint is in
// the revocation record is refused from the record with no provider call,
// however many presentations come in, concurrent or across intervals, and
// a later unspent answer (a reorg) never clears it while the process runs.
func TestRecordedRevocationIsFinalWithNoProviderCall(t *testing.T) {
	fake := newFakeWatcher()
	w := &blockingWatcher{fakeWatcher: fake, release: make(chan struct{})}
	close(w.release)
	r := newRecordFixture(t, w)
	fake.setResult(true, nil)
	present := func() error { return r.present(t, r.f.subject.PubKey(), r.x) }
	if present() == nil {
		t.Fatal("a spent outpoint was admitted")
	}
	requireCalls := func(step string) {
		t.Helper()
		if got := w.calls.Load(); got != 1 {
			t.Fatalf("%s: %d provider calls, want only the first presentation's", step, got)
		}
	}
	requireCalls("first presentation")
	for range 50 {
		if present() == nil {
			t.Fatal("a recorded revocation was admitted")
		}
	}
	r.clock.advance(UncheckedRetryInterval + time.Second)
	if present() == nil || r.gate.AdmissionState(t.Context(), r.identity) != AdmissionRevoked {
		t.Fatal("past the interval: not refused as revoked")
	}
	requireCalls("51 more presentations, across an interval")

	const callers = 16
	results := make(chan error, callers)
	for range callers {
		go func() { results <- present() }()
	}
	for range callers {
		if <-results == nil {
			t.Fatal("a concurrent presentation of a recorded outpoint was admitted")
		}
	}
	requireCalls("16 concurrent presentations")

	// A reorg: the provider now says unspent. The record stands.
	fake.setResult(false, nil)
	for range 3 {
		r.clock.advance(UncheckedRetryInterval)
		if present() == nil {
			t.Fatal("a later unspent answer cleared a recorded revocation")
		}
	}
	if r.gate.Admitted(t.Context(), r.identity) || r.gate.AdmissionState(t.Context(), r.identity) != AdmissionRevoked {
		t.Fatal("the identity is not revoked after the reorg")
	}
	requireCalls("after the reorg")
	if !isRecorded(r.gate, r.x.String()) {
		t.Fatal("the record was cleared")
	}
}

// Item 4: two Admitted callers share one failing check of an expired
// pinned admission. The second compares against the snapshot it took
// before the first rescheduled; both keep the pin's claim, and the next
// call agrees. Deterministic: the second caller's recheck runs with its
// stale snapshot after the first caller's has finished.
func TestPinnedAdmissionCallersSharingAFailedCheckAgree(t *testing.T) {
	w := newFakeWatcher()
	r := newRecordFixture(t, w)
	if err := r.present(t, r.f.subject.PubKey(), r.x); err != nil {
		t.Fatal(err)
	}
	if _, err := r.gate.PinAdmission(r.identity, r.x.String()); err != nil {
		t.Fatal(err)
	}
	r.clock.advance(2 * time.Hour)
	w.setResult(false, errors.New("providers down"))
	key := cacheKey{identity: r.identity, typ: r.f.typ, outpoint: canon(r.x.String())}
	r.gate.mu.Lock()
	second := dueAdmission{key: key, adm: r.gate.cache[key]} // the second caller's snapshot
	r.gate.mu.Unlock()
	now := r.clock.Now()
	if !r.gate.Admitted(t.Context(), r.identity) {
		t.Fatal("first caller: the pin lost its claim")
	}
	if !r.gate.recheckAdmission(t.Context(), r.identity, second, now, true) {
		t.Fatal("second caller sharing the failed check lost the pin's claim")
	}
	if !r.gate.Admitted(t.Context(), r.identity) || !r.gate.AdmissionMatches(r.identity, r.x.String()) {
		t.Fatal("the next call disagrees")
	}
	if checks := w.checkCount(); checks != 2 {
		t.Fatalf("%d provider checks, want 2 (the admission and one shared failed recheck)", checks)
	}
}

// Item 5: a failed strict restore publishes the admission and its
// unchecked flag in one step: a reader at the point between the two old
// steps never sees it current.
func TestFailedStrictRestoreIsNeverCurrent(t *testing.T) {
	w := newFakeWatcher()
	r := newRecordFixture(t, w)
	w.setResult(false, errors.New("providers down"))
	seen := AdmissionCurrent
	r.gate.testRestoreStored = func() { seen = r.gate.AdmissionState(context.Background(), r.identity) }
	_ = r.gate.RestoreAdmission(t.Context(), r.identity, r.x.String())
	if seen == AdmissionCurrent {
		t.Fatal("a reader during the restore saw the unchecked admission current")
	}
}

// Item 6 (cache.go's strict-restore marking): a failed strict restore keeps
// the claim (Admitted, pinned) but is unchecked for AdmissionState.
func TestFailedStrictRestoreKeepsTheClaimButIsUnchecked(t *testing.T) {
	w := newFakeWatcher()
	r := newRecordFixture(t, w)
	w.setResult(false, errors.New("providers down"))
	if err := r.gate.RestoreAdmission(t.Context(), r.identity, r.x.String()); !errors.Is(err, ErrRestoredUnchecked) {
		t.Fatalf("restore = %v, want ErrRestoredUnchecked", err)
	}
	if got := r.gate.AdmissionState(t.Context(), r.identity); got != AdmissionUnchecked {
		t.Fatalf("state after a failed strict restore %v, want unchecked", got)
	}
	if !r.gate.Admitted(t.Context(), r.identity) || !r.gate.AdmissionMatches(r.identity, r.x.String()) {
		t.Fatal("the restored claim lost its pin")
	}
}

// Item 6 (the success path clearing unchecked): once a check of a pinned,
// unchecked admission succeeds, it is current for a full recheck interval:
// the next AdmissionState makes no provider call.
func TestSuccessfulCheckClearsUnchecked(t *testing.T) {
	w := newFakeWatcher()
	r := newRecordFixture(t, w)
	if err := r.present(t, r.f.subject.PubKey(), r.x); err != nil {
		t.Fatal(err)
	}
	if _, err := r.gate.PinAdmission(r.identity, r.x.String()); err != nil {
		t.Fatal(err)
	}
	r.clock.advance(2 * time.Hour)
	w.setResult(false, errors.New("providers down"))
	if got := r.gate.AdmissionState(t.Context(), r.identity); got != AdmissionUnchecked {
		t.Fatalf("pinned, provider down: %v", got)
	}
	w.setResult(false, nil)
	r.clock.advance(UncheckedRetryInterval)
	if got := r.gate.AdmissionState(t.Context(), r.identity); got != AdmissionCurrent {
		t.Fatalf("after the check succeeds: %v", got)
	}
	before := w.checkCount()
	if got := r.gate.AdmissionState(t.Context(), r.identity); got != AdmissionCurrent || w.checkCount() != before {
		t.Fatalf("the next request: %v after %d provider calls, want current after none", got, w.checkCount()-before)
	}
}

// Item 6 (the record consulted before any admission counts, which replaces
// admitted's per-identity skip): in the window after a check records a
// spend and before the admissions on it are removed, no admission of that
// outpoint counts, for Admitted, AdmissionState or a fresh presentation.
func TestRecordedOutpointNeverCountsBeforeItsAdmissionsAreRemoved(t *testing.T) {
	w := newFakeWatcher()
	r := newRecordFixture(t, w)
	if err := r.present(t, r.f.subject.PubKey(), r.x); err != nil {
		t.Fatal(err)
	}
	r.gate.mu.Lock()
	r.gate.recordRevocationLocked(canon(r.x.String()), true) // as providerCheck does
	r.gate.mu.Unlock()
	before := w.checkCount()
	if r.gate.Admitted(t.Context(), r.identity) {
		t.Fatal("Admitted counted an admission of a recorded outpoint")
	}
	if got := r.gate.AdmissionState(t.Context(), r.identity); got == AdmissionCurrent {
		t.Fatal("AdmissionState counted an admission of a recorded outpoint")
	}
	if r.present(t, r.f.subject.PubKey(), r.x) == nil {
		t.Fatal("a fresh presentation took the cached admission of a recorded outpoint")
	}
	if w.checkCount() != before {
		t.Fatal("a recorded outpoint was asked about within its interval")
	}
}

// Item 6 (noteOutcome's same-outpoint guard): a failed check of an outpoint
// already recorded revoked for the identity keeps its code revoked.
func TestFailedCheckOfARevokedOutpointStaysRevoked(t *testing.T) {
	w := newFakeWatcher()
	r := newRecordFixture(t, w)
	w.setResult(true, nil)
	if r.present(t, r.f.subject.PubKey(), r.x) == nil {
		t.Fatal("a spent outpoint was admitted")
	}
	r.clock.advance(UncheckedRetryInterval)
	w.setResult(false, errors.New("providers down"))
	if r.present(t, r.f.subject.PubKey(), r.x) == nil {
		t.Fatal("admitted with the provider down")
	}
	if got := r.gate.AdmissionState(t.Context(), r.identity); got != AdmissionRevoked {
		t.Fatalf("state %v, want revoked", got)
	}
}

// Item 6 (the expiry clear), fix 4: a recorded revocation past its
// lifetime stays revoked with no provider call while its outpoint is in the
// record, even with the provider saying unspent; once that record is
// evicted, the identity's refusal is dropped (missing), still with no
// provider call and no admission.
func TestExpiredRevocationStaysRevokedWhileRecorded(t *testing.T) {
	w := newFakeWatcher()
	r := newRecordFixture(t, w)
	w.setResult(true, nil)
	if r.present(t, r.f.subject.PubKey(), r.x) == nil {
		t.Fatal("a spent outpoint was admitted")
	}
	w.setResult(false, nil)
	r.clock.advance(outcomeLifetime)
	before := w.checkCount()
	if got := r.gate.AdmissionState(t.Context(), r.identity); got != AdmissionRevoked || w.checkCount() != before {
		t.Fatalf("expired revocation, still recorded: %v after %d provider calls, want revoked after none", got, w.checkCount()-before)
	}
	for i := range maxRevocations {
		r.gate.revokeOutpoint(canon(fmt.Sprintf("%064x.1", i)))
	}
	if isRecorded(r.gate, r.x.String()) {
		t.Fatal("setup: X's record should have been evicted")
	}
	if got := r.gate.AdmissionState(t.Context(), r.identity); got != AdmissionMissing || w.checkCount() != before {
		t.Fatalf("expired revocation, record evicted: %v after %d provider calls, want missing after none", got, w.checkCount()-before)
	}
	if r.gate.Admitted(t.Context(), r.identity) {
		t.Fatal("the identity was admitted")
	}
}
