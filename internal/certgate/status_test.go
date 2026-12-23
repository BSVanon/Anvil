package certgate

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func (w *fakeWatcher) setResult(spent bool, err error) {
	w.mu.Lock()
	w.spent, w.checkErr = spent, err
	w.mu.Unlock()
}

func TestAdmissionStateTellsRefusalsApart(t *testing.T) {
	f := newCertFixture(t)
	w := newFakeWatcher()
	gate, clock := clockedGate(t, f, w)
	identity := hex.EncodeToString(f.subject.PubKey().Compressed())
	if got := gate.AdmissionState(t.Context(), identity); got != AdmissionMissing {
		t.Fatalf("no certificate: state %v", got)
	}
	w.setResult(true, nil)
	if err := gate.Verify(t.Context(), f.subject.PubKey(), f.certificate(t, f.subject.PubKey(), f.outpoint)); err == nil {
		t.Fatal("a spent revocation outpoint was admitted")
	}
	if got := gate.AdmissionState(t.Context(), identity); got != AdmissionRevoked {
		t.Fatalf("spent outpoint: state %v, want revoked", got)
	}
	w.setResult(false, nil)
	clock.advance(UncheckedRetryInterval)
	// Fix 4: a recorded revocation is final; a later unspent answer never
	// re-admits the outpoint while the process runs.
	if err := gate.Verify(t.Context(), f.subject.PubKey(), f.certificate(t, f.subject.PubKey(), f.outpoint)); err == nil {
		t.Fatal("a recorded revocation was admitted on a later unspent answer")
	}
	if got := gate.AdmissionState(t.Context(), identity); got != AdmissionRevoked {
		t.Fatalf("recorded revocation, provider unspent: state %v, want revoked", got)
	}
	fresh := &transaction.Outpoint{Txid: chainhash.HashH([]byte("a new certificate")), Index: 0}
	if err := gate.Verify(t.Context(), f.subject.PubKey(), f.certificate(t, f.subject.PubKey(), fresh)); err != nil {
		t.Fatal(err)
	}
	if got := gate.AdmissionState(t.Context(), strings.ToUpper(identity)); got != AdmissionCurrent {
		t.Fatalf("admitted certificate: state %v", got)
	}
}

// A strict check failure leaves the certificate unchecked, not admitted; the
// next AdmissionState once UncheckedRetryInterval has passed retries only
// the revocation check.
func TestAdmissionStateRetriesAnUncheckedCertificate(t *testing.T) {
	f := newCertFixture(t)
	w := newFakeWatcher()
	now := time.Unix(1_800_000_000, 0)
	gate := f.gate(t, w, func(cfg *Config) { cfg.Now = func() time.Time { return now } })
	identity := hex.EncodeToString(f.subject.PubKey().Compressed())
	w.setResult(false, errors.New("providers down"))
	if err := gate.Verify(t.Context(), f.subject.PubKey(), f.certificate(t, f.subject.PubKey(), f.outpoint)); err == nil {
		t.Fatal("strict mode admitted an unchecked certificate")
	}
	if got := gate.AdmissionState(t.Context(), identity); got != AdmissionUnchecked {
		t.Fatalf("failed check: state %v, want unchecked", got)
	}
	if gate.Admitted(t.Context(), identity) {
		t.Fatal("an unchecked certificate is admitted")
	}
	w.setResult(false, nil)
	now = now.Add(UncheckedRetryInterval)
	if got := gate.AdmissionState(t.Context(), identity); got != AdmissionCurrent {
		t.Fatalf("recovered check: state %v, want current", got)
	}
	if !gate.Admitted(t.Context(), identity) {
		t.Fatal("a recovered check did not admit")
	}

	other, _ := ec.NewPrivateKey()
	otherID := hex.EncodeToString(other.PubKey().Compressed())
	outpoint := &transaction.Outpoint{Txid: chainhash.HashH([]byte("other")), Index: 0}
	w.setResult(false, errors.New("providers down"))
	_ = gate.Verify(t.Context(), other.PubKey(), f.certificate(t, other.PubKey(), outpoint))
	w.setResult(true, nil)
	now = now.Add(UncheckedRetryInterval)
	if got := gate.AdmissionState(t.Context(), otherID); got != AdmissionRevoked {
		t.Fatalf("retry found the outpoint spent: state %v, want revoked", got)
	}
}

func TestAdmissionStateAfterVerifiedSpendIsRevoked(t *testing.T) {
	f := newCertFixture(t)
	w := newFakeWatcher()
	gate := f.gate(t, w, nil)
	identity := hex.EncodeToString(f.subject.PubKey().Compressed())
	if err := gate.Verify(t.Context(), f.subject.PubKey(), f.certificate(t, f.subject.PubKey(), f.outpoint)); err != nil {
		t.Fatal(err)
	}
	revoked := make(chan struct{}, 1)
	gate.OnRevoke("test", func(string) { revoked <- struct{}{} })
	gate.SetSpendVerifier(func(context.Context, string, string) (int, error) { return 0, nil })
	w.callback(f.outpoint.String(), strings.Repeat("c", 64))
	select {
	case <-revoked:
	case <-time.After(time.Second):
		t.Fatal("verified spend did not revoke")
	}
	if got := gate.AdmissionState(t.Context(), identity); got != AdmissionRevoked {
		t.Fatalf("after a verified spend: state %v, want revoked", got)
	}
}

func TestAdmissionOutcomesAreBounded(t *testing.T) {
	f := newCertFixture(t)
	gate := f.gate(t, newFakeWatcher(), nil)
	for i := range maxAdmissions + 5 {
		gate.noteOutcome(fmt.Sprintf("%066x", i), AdmissionRevoked, cacheKey{}, false)
	}
	gate.mu.Lock()
	size, ordered := len(gate.outcomes), gate.outcomeOrder.Len()
	gate.mu.Unlock()
	if size != maxAdmissions || ordered != maxAdmissions {
		t.Fatalf("outcomes = %d/%d, want %d", size, ordered, maxAdmissions)
	}
	if got := gate.AdmissionState(t.Context(), fmt.Sprintf("%066x", 0)); got != AdmissionMissing {
		t.Fatalf("evicted identity state %v, want missing (still refused)", got)
	}
}
