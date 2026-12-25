package nodepost

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// interruptAfter runs a wallet operation that checkpoints the release and,
// for replacement_signed, the signed candidate, then fails before its wallet
// transaction commits, so the wallet rolls back.
func (c *offlineCase) interruptAfter(t *testing.T, stage recoveryStage, replacement Candidate) {
	t.Helper()
	_, err := c.p.ReplaceOffline(t.Context(), c.lock, "tm_fixture", func(context.Context, Candidate, *Candidate, bool) (func(context.Context, func(*Candidate) error) (Candidate, error), error) {
		return func(_ context.Context, checkpoint func(*Candidate) error) (Candidate, error) {
			if err := checkpoint(nil); err != nil {
				return Candidate{}, err
			}
			if stage == recoverySigned {
				if err := checkpoint(&replacement); err != nil {
					return Candidate{}, err
				}
			}
			return Candidate{}, errors.New("transient build failure; wallet transaction rolled back")
		}, nil
	})
	if err == nil || c.stage(t) != stage {
		t.Fatalf("setup: err=%v stage=%q", err, c.stage(t))
	}
	c.spends.strict = nil
}

// signNew is a wallet that would build, sign and save a new replacement.
func signNew(replacement Candidate, signed *bool) PrepareReplacement {
	return func(context.Context, Candidate, *Candidate, bool) (func(context.Context, func(*Candidate) error) (Candidate, error), error) {
		return func(_ context.Context, checkpoint func(*Candidate) error) (Candidate, error) {
			if err := checkpoint(nil); err != nil {
				return Candidate{}, err
			}
			*signed = true
			return replacement, checkpoint(&replacement)
		}, nil
	}
}

// Fix 2 item 1 (reviewer repro): coin_freed and replacement_signed markers are
// written before the wallet commits. A rerun whose original still holds every
// input re-checks eligibility; when input three is refused it clears the
// marker and signs nothing.
func TestUncommittedRerunRechecksEligibility(t *testing.T) {
	for _, stage := range []recoveryStage{recoveryFreed, recoverySigned} {
		t.Run(string(stage), func(t *testing.T) {
			c := newOfflineCase(t)
			c.interruptAfter(t, stage, multiSignedFixture(t, 3, 4, 3, 2))
			c.spends.refused[c.original.Funding[2]] = true
			before := c.journalBytes(t)
			signed := false
			id, err := c.p.ReplaceOfflineChecked(t.Context(), c.lock, "tm_fixture", signNew(multiSignedFixture(t, 2, 4, 3, 2), &signed),
				func(context.Context, Candidate) bool { return true })
			status, pending, statusErr := c.p.Status("tm_fixture")
			if id != "" || !errors.Is(err, ErrReplacement) || signed || RecoveryInterrupted(c.dir) ||
				!slices.Equal(c.spends.strict, c.original.Funding) || !slices.Equal(before, c.journalBytes(t)) ||
				statusErr != nil || !pending || status.Replacement != "" {
				t.Fatalf("rerun: id=%q err=%v signed=%v checked=%v status=%+v", id, err, signed, c.spends.strict, status)
			}
		})
	}
}

// Without a claim read-back the same rerun still checks eligibility and then
// refuses the release a new build needs; the marker stays.
func TestUncommittedRerunWithoutClaimsIsFinishOnly(t *testing.T) {
	for _, stage := range []recoveryStage{recoveryFreed, recoverySigned} {
		t.Run(string(stage), func(t *testing.T) {
			c := newOfflineCase(t)
			c.interruptAfter(t, stage, multiSignedFixture(t, 3, 4, 3, 2))
			c.spends.refused[c.original.Funding[2]] = true
			signed := false
			id, err := c.p.ReplaceOffline(t.Context(), c.lock, "tm_fixture", signNew(multiSignedFixture(t, 2, 4, 3, 2), &signed))
			if id != "" || err == nil || signed || c.stage(t) != stage || !slices.Equal(c.spends.strict, c.original.Funding) {
				t.Fatalf("rerun: id=%q err=%v signed=%v stage=%q checked=%v", id, err, signed, c.stage(t), c.spends.strict)
			}
		})
	}
}

// Fix 2 item 2: with no all-provider checker no replacement is built, single
// input included, on a fresh run or on a rerun without a committed one.
func TestOfflineRefusesWithoutSpendChecker(t *testing.T) {
	for _, inputs := range []int{1, 3} {
		t.Run(map[int]string{1: "single-input", 3: "three-input"}[inputs], func(t *testing.T) {
			dir, n := t.TempDir(), newPostTest()
			original := signedFixture(t, 1, 1)
			if inputs == 3 {
				original = multiSignedFixture(t, 1, 2, 3, 4)
			}
			deps := n.deps()
			deps.Spends = nil
			p := Open(dir, 2, deps)
			submitFixture(t, p, original)
			n.tip += 2
			lock, err := LockDataDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			id, err := p.ReplaceOffline(t.Context(), lock, "tm_fixture", refusePrepare(t))
			if id != "" || !errors.Is(err, ErrReplacement) || RecoveryInterrupted(dir) {
				t.Fatalf("fresh run without a checker: id=%q err=%v", id, err)
			}
			if err := os.WriteFile(filepath.Join(dir, recoveryMarker), []byte("tm_fixture"), 0600); err != nil {
				t.Fatal(err)
			}
			refused := 0
			id, err = p.ReplaceOffline(t.Context(), lock, "tm_fixture", buildAttempt(t, &refused))
			if id != "" || !errors.Is(err, ErrOffline) || refused != 1 || !RecoveryInterrupted(dir) {
				t.Fatalf("rerun without a checker: id=%q err=%v refused=%d", id, err, refused)
			}
		})
	}
}
