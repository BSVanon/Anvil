package nodepost

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

func TestSettledAdvertAdmissionOutlivesTrackerExpiry(t *testing.T) {
	n, dir, c := newPostTest(), t.TempDir(), signedFixture(t, 1, 1)
	p := Open(dir, 0, n.deps())
	reserveMint(t, p, c)
	submitFixture(t, p, c)
	setProof(t, n, c, n.tip, true)
	processFixture(t, p)

	const expiry = 7 * 24 * time.Hour
	now := time.Now().Add(expiry + time.Hour)
	unavailable := errors.New("admission unavailable")
	var admitOK bool
	var admissions, remote, expired int
	delivery := Delivery{
		Admit: func(context.Context, Entry, Candidate) error {
			admissions++
			if !admitOK {
				return unavailable
			}
			return nil
		},
		Send: func(context.Context, Entry, Candidate, Tracker) error {
			remote++
			return errors.New("tracker unavailable")
		},
		Expired: func(Entry, Tracker) { expired++ },
	}
	if err := p.RetryDelivery(t.Context(), now, expiry, delivery); !errors.Is(err, unavailable) {
		t.Fatalf("admission failure = %v", err)
	}
	p = Open(dir, 0, n.deps())
	entries, err := p.Entries()
	if err != nil || len(entries) != 1 || !slices.Equal(entries[0].Intent.Names, []string{"tm_fixture"}) ||
		entries[0].LocalAdmitted || !p.Pending("tm_fixture") || remote != 0 || expired != 0 {
		t.Fatal("admission failure dropped the reservation or attempted tracker delivery")
	}
	admitOK = true
	if err := p.RetryDelivery(t.Context(), now, expiry, delivery); err != nil {
		t.Fatal(err)
	}
	if p.Pending("tm_fixture") || admissions != 2 || remote != 1 || expired != 1 {
		t.Fatalf("final entry or delivery counts: pending=%v admissions=%d remote=%d expired=%d",
			p.Pending("tm_fixture"), admissions, remote, expired)
	}
}

func TestAdvertReplacementDeliveryUsesSettledWinner(t *testing.T) {
	for _, replacementWins := range []bool{false, true} {
		name := "original wins"
		if replacementWins {
			name = "replacement wins"
		}
		t.Run(name, func(t *testing.T) {
			n, dir := newPostTest(), t.TempDir()
			original, replacement := signedFixture(t, 1, 1), signedFixture(t, 2, 1)
			p := Open(dir, 0, n.deps())
			reserveMint(t, p, original)
			submitFixture(t, p, original)
			var local, sent, removed []string
			delivery := Delivery{
				Admit: func(_ context.Context, _ Entry, candidate Candidate) error {
					local = append(local, candidate.TxID)
					return nil
				},
				Send: func(_ context.Context, _ Entry, candidate Candidate, _ Tracker) error {
					sent = append(sent, candidate.TxID)
					return nil
				},
				Retire: func(_ context.Context, _ Entry, candidate Candidate) error {
					removed = append(removed, candidate.TxID)
					return nil
				},
			}
			retry := func() {
				t.Helper()
				if err := p.RetryDelivery(t.Context(), time.Now(), 7*24*time.Hour, delivery); err != nil {
					t.Fatal(err)
				}
			}
			retry()
			replacement.Change, _ = n.SnapshotChange(t.Context(), replacement)
			if err := p.update(func(j *journal) error {
				j.Entries[0].Replacement = &replacement
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			winner := original
			if replacementWins {
				winner = replacement
			}
			setProof(t, n, winner, n.tip, true)
			processFixture(t, p)
			retry()
			if !slices.Equal(local, []string{original.TxID}) || !slices.Equal(sent, local) || len(removed) != 0 {
				t.Fatal("shallow proof changed local admission or delivery")
			}
			n.tip += settlementDepth - 1
			processFixture(t, p)
			retry()
			want := []string{original.TxID}
			if replacementWins {
				want = append(want, replacement.TxID)
				if !slices.Equal(removed, []string{original.TxID}) {
					t.Fatalf("loser cleanup = %v", removed)
				}
			}
			if !slices.Equal(local, want) || !slices.Equal(sent, want) || p.Pending("tm_fixture") {
				t.Fatalf("delivery after settlement: admitted %v sent %v", local, sent)
			}
		})
	}
}

func TestLateReplacementStartsFreshTrackerWindow(t *testing.T) {
	n := newPostTest()
	p := Open(t.TempDir(), 0, n.deps())
	original, replacement := signedFixture(t, 1, 1), signedFixture(t, 2, 1)
	reserveMint(t, p, original)
	submitFixture(t, p, original)
	now := time.Now().UTC()
	const expiry = 7 * 24 * time.Hour
	dayOne := now.Add(-8 * 24 * time.Hour)
	if err := p.update(func(j *journal) error {
		j.Entries[0].FirstSeen = dayOne
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var sent []string
	offline := false
	unavailable := errors.New("tracker unavailable")
	delivery := Delivery{
		Admit:  func(context.Context, Entry, Candidate) error { return nil },
		Retire: func(context.Context, Entry, Candidate) error { return nil },
		Send: func(_ context.Context, _ Entry, candidate Candidate, _ Tracker) error {
			if offline {
				return unavailable
			}
			sent = append(sent, candidate.TxID)
			return nil
		},
	}
	if err := p.RetryDelivery(t.Context(), dayOne, expiry, delivery); err != nil {
		t.Fatal(err)
	}
	replacement.Change, _ = n.SnapshotChange(t.Context(), replacement)
	if err := p.update(func(j *journal) error {
		j.Entries[0].Replacement = &replacement
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	setProof(t, n, replacement, n.tip-settlementDepth+1, true)
	processFixture(t, p)

	offline = true
	if err := p.RetryDelivery(t.Context(), now, expiry, delivery); !errors.Is(err, unavailable) || !p.Pending("tm_fixture") {
		t.Fatalf("day-eight winner lost its retry window: %v", err)
	}
	offline = false
	if err := p.RetryDelivery(t.Context(), now.Add(time.Hour), expiry, delivery); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(sent, []string{original.TxID, replacement.TxID}) || p.Pending("tm_fixture") {
		t.Fatalf("tracker received %v, want the original and its replacement", sent)
	}
}
