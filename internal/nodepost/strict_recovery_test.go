package nodepost

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// staleSpends answers the cached check with a stale "unspent" (or a claimed
// spend with no proof), while the all-provider check refuses the coins in
// refused, as an unavailable, unverifiable or spent report does.
type staleSpends struct {
	*postTest
	claimed string
	refused map[string]bool
	strict  []string
}

func (s *staleSpends) Check(context.Context, string) (bool, string, error) {
	return s.claimed != "", s.claimed, nil
}

func (s *staleSpends) CheckUnspentEverywhere(_ context.Context, coin, retry string) bool {
	s.strict = append(s.strict, coin)
	return retry == "" && !s.refused[coin]
}

type offlineCase struct {
	dir      string
	n        *postTest
	spends   *staleSpends
	p        *Poster
	lock     *DirLock
	original Candidate
}

func newOfflineCase(t *testing.T) *offlineCase {
	t.Helper()
	c := &offlineCase{dir: t.TempDir(), n: newPostTest(), original: multiSignedFixture(t, 1, 2, 3, 4)}
	c.spends = &staleSpends{postTest: c.n, refused: map[string]bool{}}
	deps := c.n.deps()
	deps.Spends = c.spends
	c.p = Open(c.dir, 2, deps)
	submitFixture(t, c.p, c.original)
	c.n.tip += 2
	lock, err := LockDataDir(c.dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lock.Close() })
	c.lock = lock
	return c
}

func (c *offlineCase) journalBytes(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(c.dir, journalName))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func (c *offlineCase) stage(t *testing.T) recoveryStage {
	t.Helper()
	marker, err := readRecovery(filepath.Join(c.dir, recoveryMarker))
	if err != nil {
		t.Fatal(err)
	}
	return marker.Stage
}

// stopBeforeRelease leaves the prepared marker: eligibility passed and the
// marker is durable, but the wallet released nothing.
func (c *offlineCase) stopBeforeRelease(t *testing.T) {
	t.Helper()
	_, err := c.p.ReplaceOffline(t.Context(), c.lock, "tm_fixture", func(context.Context, Candidate, *Candidate, bool) (func(context.Context, func(*Candidate) error) (Candidate, error), error) {
		return func(context.Context, func(*Candidate) error) (Candidate, error) {
			return Candidate{}, errors.New("fixture stops before release")
		}, nil
	})
	if !errors.Is(err, ErrOffline) || c.stage(t) != recoveryPrepared {
		t.Fatalf("prepared interruption: %v stage=%q", err, c.stage(t))
	}
	c.spends.strict = nil
}

// buildAttempt is a wallet operation that starts a new build: it asks for the
// release checkpoint first and stops when that is refused.
func buildAttempt(t *testing.T, refused *int) PrepareReplacement {
	return func(_ context.Context, _ Candidate, previous *Candidate, resuming bool) (func(context.Context, func(*Candidate) error) (Candidate, error), error) {
		if previous != nil || !resuming {
			t.Fatalf("unexpected wallet preparation: previous=%v resuming=%v", previous, resuming)
		}
		return func(_ context.Context, checkpoint func(*Candidate) error) (Candidate, error) {
			err := checkpoint(nil)
			if err == nil {
				t.Fatal("an ineligible prepared rerun allowed a release")
			}
			*refused++
			return Candidate{}, err
		}, nil
	}
}

func refusePrepare(t *testing.T) PrepareReplacement {
	return func(context.Context, Candidate, *Candidate, bool) (func(context.Context, func(*Candidate) error) (Candidate, error), error) {
		t.Fatal("wallet preparation was reached")
		return nil, nil
	}
}

// Item 1: fresh recovery asks every provider about every input. A stale
// unspent from the cached check never makes the coin eligible, and a claimed
// spend without a proof never settles anything.
func TestOfflineRecoveryUsesAllProviderCheck(t *testing.T) {
	c := newOfflineCase(t)
	c.spends.refused[c.original.Funding[2]] = true
	before := c.journalBytes(t)
	id, err := c.p.ReplaceOffline(t.Context(), c.lock, "tm_fixture", refusePrepare(t))
	if id != "" || !errors.Is(err, ErrReplacement) || !slices.Equal(c.spends.strict, c.original.Funding) ||
		!bytes.Equal(before, c.journalBytes(t)) || RecoveryInterrupted(c.dir) {
		t.Fatalf("refusal: id=%q err=%v checked=%v", id, err, c.spends.strict)
	}
	c.spends.claimed = "spent-without-proof"
	c.n.tip += 10
	processFixture(t, c.p)
	if !c.p.Pending("tm_fixture") || len(c.n.merged) != 0 || len(c.n.retired) != 0 {
		t.Fatalf("an unproven report settled: merged=%v retired=%v", c.n.merged, c.n.retired)
	}
}

// Item 2: a prepared marker re-checks eligibility before any rebuild. Without
// a claim check the marker stays, and the release a new build needs first is
// refused, so the wallet never signs.
func TestPreparedRerunRechecksEligibility(t *testing.T) {
	c := newOfflineCase(t)
	c.stopBeforeRelease(t)
	c.spends.refused[c.original.Funding[2]] = true
	before := c.journalBytes(t)
	refused := 0
	id, err := c.p.ReplaceOffline(t.Context(), c.lock, "tm_fixture", buildAttempt(t, &refused))
	if id != "" || !errors.Is(err, ErrOffline) || c.stage(t) != recoveryPrepared || refused != 1 ||
		!slices.Equal(c.spends.strict, c.original.Funding) || !bytes.Equal(before, c.journalBytes(t)) {
		t.Fatalf("ineligible prepared rerun: id=%q err=%v refused=%d checked=%v", id, err, refused, c.spends.strict)
	}
}

// An ineligible key-only marker still finishes a replacement the wallet had
// already committed: that path checkpoints only the signed candidate.
func TestPreparedRerunFinishesCommittedReplacement(t *testing.T) {
	c := newOfflineCase(t)
	replacement := multiSignedFixture(t, 2, 4, 3, 2)
	if err := os.WriteFile(filepath.Join(c.dir, recoveryMarker), []byte("tm_fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	c.spends.refused[c.original.Funding[2]] = true
	id, err := c.p.ReplaceOfflineChecked(t.Context(), c.lock, "tm_fixture", func(_ context.Context, _ Candidate, previous *Candidate, resuming bool) (func(context.Context, func(*Candidate) error) (Candidate, error), error) {
		return func(_ context.Context, checkpoint func(*Candidate) error) (Candidate, error) {
			return replacement, checkpoint(&replacement)
		}, nil
	}, func(context.Context, Candidate) bool { return false })
	status, pending, statusErr := c.p.Status("tm_fixture")
	if err != nil || id != replacement.TxID || RecoveryInterrupted(c.dir) || statusErr != nil || !pending || status.Replacement != replacement.TxID {
		t.Fatalf("committed legacy resume: id=%q err=%v status=%+v", id, err, status)
	}
}

func TestPreparedRerunClearsOnlyHeldMarker(t *testing.T) {
	c := newOfflineCase(t)
	c.stopBeforeRelease(t)
	c.spends.refused[c.original.Funding[2]] = true
	before := c.journalBytes(t)
	var asked []string
	holds := func(held bool) HoldsOriginal {
		return func(_ context.Context, original Candidate) bool {
			asked = append(asked, original.TxID)
			return held
		}
	}
	refused := 0
	id, err := c.p.ReplaceOfflineChecked(t.Context(), c.lock, "tm_fixture", buildAttempt(t, &refused), holds(false))
	if id != "" || !errors.Is(err, ErrOffline) || c.stage(t) != recoveryPrepared || len(asked) != 1 || refused != 1 {
		t.Fatalf("unconfirmed claims cleared the marker: id=%q err=%v asked=%v refused=%d", id, err, asked, refused)
	}
	id, err = c.p.ReplaceOfflineChecked(t.Context(), c.lock, "tm_fixture", refusePrepare(t), holds(true))
	if id != "" || !errors.Is(err, ErrReplacement) || RecoveryInterrupted(c.dir) ||
		!slices.Equal(asked, []string{c.original.TxID, c.original.TxID}) || !bytes.Equal(before, c.journalBytes(t)) {
		t.Fatalf("held original: id=%q err=%v asked=%v marker=%v", id, err, asked, RecoveryInterrupted(c.dir))
	}
	status, pending, err := c.p.Status("tm_fixture")
	if err != nil || !pending || status.Replacement != "" || status.TxID != c.original.TxID {
		t.Fatalf("original entry after clearing: %+v %t %v", status, pending, err)
	}
	// Eligible again: the prepared rerun resumes the wallet operation.
	c2 := newOfflineCase(t)
	c2.stopBeforeRelease(t)
	resumed := false
	_, err = c2.p.ReplaceOfflineChecked(t.Context(), c2.lock, "tm_fixture", func(_ context.Context, _ Candidate, previous *Candidate, resuming bool) (func(context.Context, func(*Candidate) error) (Candidate, error), error) {
		resumed = resuming && previous == nil
		return nil, ErrClaimRestored
	}, holds(true))
	if !resumed || !errors.Is(err, ErrClaimRestored) || RecoveryInterrupted(c2.dir) || !slices.Equal(c2.spends.strict, c2.original.Funding) {
		t.Fatalf("eligible prepared rerun: resumed=%v err=%v checked=%v", resumed, err, c2.spends.strict)
	}
}

// Item 2: once the wallet committed a replacement (its original no longer
// holds the inputs) or the journal saved it, a rerun finishes it without
// consulting eligibility. Only a marker rerun asks the wallet for its claims.
func TestCommittedReplacementSkipsEligibility(t *testing.T) {
	for _, tc := range []struct {
		name  string
		write int
		stage recoveryStage
		asked int
	}{
		{name: "signed-marker", write: 3, stage: recoverySigned, asked: 1},
		{name: "journal-renamed", write: 4, stage: recoverySigned},
		{name: "both-saved", write: 5, stage: recoverySaved},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newOfflineCase(t)
			replacement := multiSignedFixture(t, 2, 4, 3, 2)
			syncs := 0
			c.p.sync.file = func(f *os.File) error {
				if info, err := f.Stat(); err == nil && info.IsDir() {
					if syncs++; syncs == tc.write {
						return errors.New("fixture interrupted directory sync")
					}
				}
				return f.Sync()
			}
			run := func(_ context.Context, _ Candidate, previous *Candidate, _ bool) (func(context.Context, func(*Candidate) error) (Candidate, error), error) {
				return func(_ context.Context, checkpoint func(*Candidate) error) (Candidate, error) {
					if previous != nil {
						return *previous, nil
					}
					if err := checkpoint(nil); err != nil {
						return Candidate{}, err
					}
					return replacement, checkpoint(&replacement)
				}, nil
			}
			if _, err := c.p.ReplaceOffline(t.Context(), c.lock, "tm_fixture", run); !errors.Is(err, ErrOffline) || c.stage(t) != tc.stage {
				t.Fatalf("interruption: %v stage=%q", err, c.stage(t))
			}
			c.p.sync.file = (*os.File).Sync
			c.spends.strict = nil
			c.spends.refused[c.original.Funding[2]] = true
			asked := 0
			id, err := c.p.ReplaceOfflineChecked(t.Context(), c.lock, "tm_fixture", run, func(context.Context, Candidate) bool {
				if asked++; tc.asked == 0 {
					t.Fatal("claim check was reached")
				}
				return false // the committed replacement claims the inputs
			})
			status, pending, statusErr := c.p.Status("tm_fixture")
			if err != nil || id != replacement.TxID || RecoveryInterrupted(c.dir) || len(c.spends.strict) != 0 || asked != tc.asked ||
				statusErr != nil || !pending || status.Replacement != replacement.TxID {
				t.Fatalf("resume: id=%q err=%v checked=%v asked=%d status=%+v", id, err, c.spends.strict, asked, status)
			}
		})
	}
}
