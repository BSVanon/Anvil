package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/certgate"
	"github.com/BSVanon/Anvil/internal/spendwatch"
)

var reconcileModes = []string{"strict", "lazy"}

// TestReconcileKeepsMembersWhenTheCheckFails: with every provider failing,
// the reconcile revokes (and so broadcasts) nothing in either mode. The
// member stays current and pinned, the failure is counted and reported as
// certgate.ErrRestoredUnchecked, and once the providers answer, the first
// use of the admission after a minute checks it again and keeps it.
func TestReconcileKeepsMembersWhenTheCheckFails(t *testing.T) {
	for _, mode := range reconcileModes {
		t.Run(mode, func(t *testing.T) {
			f := newHomeFixture(t, 1)
			stub := newHomeSpendStub(t)
			stub.update(func(s *homeSpendStub) { s.fail = true })
			clock := &homeClock{now: time.Now()}
			gate := newHomeGate(t, mode, time.Millisecond, f.txs, stub, clock)

			revocations, err := ReconcilePrivateHomeAdmissions(t.Context(), f.registry, gate)
			if len(revocations) != 0 {
				t.Fatalf("revoked, and so broadcast, %+v", revocations)
			}
			if !errors.Is(err, certgate.ErrRestoredUnchecked) || errors.Is(err, certgate.ErrRevoked) {
				t.Fatalf("got %v, want ErrRestoredUnchecked", err)
			}
			f.requireCurrent(t, true)
			if len(f.cutoffs(t)) != 0 {
				t.Fatal("a revocation cutoff was recorded")
			}
			if !gate.AdmissionMatches(f.members[0], f.outpoint(0)) {
				t.Fatal("the admission was not restored and pinned")
			}
			if n := gate.Stats()["certgate_check_errors"]; n != 1 {
				t.Fatalf("certgate_check_errors = %d, want 1", n)
			}

			stub.update(func(s *homeSpendStub) { s.fail = false })
			before := stub.count()
			clock.advance(time.Minute + time.Second)
			if !gate.Admitted(t.Context(), f.members[0]) {
				t.Fatal("the restored admission did not survive its recheck")
			}
			if stub.count() == before {
				t.Fatal("no revocation check was made a minute after the restore")
			}
		})
	}
}

// TestReconcileRevokesOnAVerifiedSpend: a script-valid spend of a member's
// revocation outpoint revokes that member in either mode, returned for
// broadcast with its cutoff; the other member is untouched.
func TestReconcileRevokesOnAVerifiedSpend(t *testing.T) {
	for _, mode := range reconcileModes {
		t.Run(mode, func(t *testing.T) {
			f := newHomeFixture(t, 2)
			stub := newHomeSpendStub(t)
			spender := f.spend(0)
			stub.update(func(s *homeSpendStub) { s.spends[f.txid(0)] = spender })
			gate := newHomeGate(t, mode, time.Millisecond, f.txs, stub, nil)

			revocations, err := ReconcilePrivateHomeAdmissions(t.Context(), f.registry, gate)
			if err != nil {
				t.Fatal(err)
			}
			if len(revocations) != 1 || revocations[0].Member != f.members[0] || revocations[0].BeforeIssuedAt != f.issued[0] {
				t.Fatalf("revocations for broadcast = %+v, want member 0's", revocations)
			}
			f.requireCurrent(t, false, true)
			if cutoffs := f.cutoffs(t); len(cutoffs) != 1 || cutoffs[0].Member != f.members[0] {
				t.Fatalf("revocation cutoffs = %+v", cutoffs)
			}
			if gate.AdmissionMatches(f.members[0], f.outpoint(0)) || !gate.AdmissionMatches(f.members[1], f.outpoint(1)) {
				t.Fatal("only the revoked member's admission should be gone")
			}
			if n := gate.Stats()["certgate_check_errors"]; n != 0 {
				t.Fatalf("certgate_check_errors = %d, want 0", n)
			}
		})
	}
}

// TestReconcileKeepsTheRestWhenItsContextEnds: the pass's ctx ends while
// the second member's providers hang. No member is revoked: the first is
// restored checked, and the second and third are restored unchecked, each
// due for its next check within a minute, while the first is not due for
// the full recheck interval.
func TestReconcileKeepsTheRestWhenItsContextEnds(t *testing.T) {
	f := newHomeFixture(t, 3)
	stub := newHomeSpendStub(t)
	stub.update(func(s *homeSpendStub) { s.hang[f.txid(1)], s.hang[f.txid(2)] = true, true })
	clock := &homeClock{now: time.Now()}
	gate := newHomeGate(t, "strict", time.Millisecond, f.txs, stub, clock)

	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	revocations, err := ReconcilePrivateHomeAdmissions(ctx, f.registry, gate)
	if len(revocations) != 0 {
		t.Fatalf("revoked, and so broadcast, %+v", revocations)
	}
	if !errors.Is(err, certgate.ErrRestoredUnchecked) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want ErrRestoredUnchecked from the ended ctx", err)
	}
	f.requireCurrent(t, true, true, true)
	for i := range f.members {
		if !gate.AdmissionMatches(f.members[i], f.outpoint(i)) {
			t.Fatalf("member %d's admission was not restored and pinned", i)
		}
	}
	if n := gate.Stats()["certgate_check_errors"]; n != 2 {
		t.Fatalf("certgate_check_errors = %d, want 2", n)
	}

	stub.update(func(s *homeSpendStub) { s.hang = map[string]bool{} })
	clock.advance(time.Minute + time.Second)
	for i, wantCheck := range []bool{false, true, true} {
		before := stub.count()
		if !gate.Admitted(t.Context(), f.members[i]) {
			t.Fatalf("member %d is no longer admitted", i)
		}
		if checked := stub.count() != before; checked != wantCheck {
			t.Fatalf("member %d checked again a minute after the restore: %v, want %v", i, checked, wantCheck)
		}
	}
}

// TestReconcileOfValidMembersRevokesNone (the review's exp J): five valid
// members, every provider honest, strict mode, the startup pass's 20 s ctx.
// None is revoked, nothing fails, whether lookups are paced by the
// Watcher's default one-second RequestGap or by the providers' own gates
// alone (a 1 ms RequestGap), where most lookups find a provider busy.
func TestReconcileOfValidMembersRevokesNone(t *testing.T) {
	for _, gap := range []time.Duration{0, time.Millisecond} {
		t.Run(gap.String(), func(t *testing.T) {
			f := newHomeFixture(t, 5)
			stub := newHomeSpendStub(t)
			gate := newHomeGate(t, "strict", gap, f.txs, stub, nil)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()

			revocations, err := ReconcilePrivateHomeAdmissions(ctx, f.registry, gate)
			if err != nil || len(revocations) != 0 {
				t.Fatalf("revocations = %+v, error = %v; want none of 5 and no error", revocations, err)
			}
			f.requireCurrent(t, true, true, true, true, true)
			if n := gate.Stats()["certgate_check_errors"]; n != 0 {
				t.Fatalf("certgate_check_errors = %d, want 0", n)
			}
		})
	}
}

// TestStatusReportsSpendWatchCounters: GET /status gains "spend_watch",
// keyed by watch name, only while a counter source is registered.
func TestStatusReportsSpendWatchCounters(t *testing.T) {
	srv := testServer(t)
	status := func() map[string]any {
		t.Helper()
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/status", nil))
		var body map[string]any
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil {
			t.Fatalf("GET /status = %d %s", w.Code, w.Body.String())
		}
		return body
	}
	if _, ok := status()["spend_watch"]; ok {
		t.Fatal("spend_watch is present with no source registered")
	}

	watch := spendwatch.New(spendwatch.Config{})
	srv.SetSpendWatchStatus("certgate", watch.StatusCounters)
	srv.SetSpendWatchStatus("tracking", func() map[string]int64 {
		return map[string]int64{"second_opinions_skipped": 3, "unverifiable_spent_claims": 2}
	})
	sw, _ := status()["spend_watch"].(map[string]any)
	certgateCounters, _ := sw["certgate"].(map[string]any)
	for _, key := range []string{"second_opinions_skipped", "unverifiable_spent_claims", "unverifiable_spent_claims_whatsonchain"} {
		if v, ok := certgateCounters[key].(float64); !ok || v != 0 {
			t.Fatalf("spend_watch.certgate[%q] = %v, want 0", key, certgateCounters[key])
		}
	}
	tracking, _ := sw["tracking"].(map[string]any)
	if tracking["second_opinions_skipped"] != float64(3) || tracking["unverifiable_spent_claims"] != float64(2) {
		t.Fatalf("spend_watch.tracking = %v", tracking)
	}

	srv.SetSpendWatchStatus("certgate", nil)
	srv.SetSpendWatchStatus("tracking", nil)
	if _, ok := status()["spend_watch"]; ok {
		t.Fatal("spend_watch is still present after its sources were removed")
	}
}
