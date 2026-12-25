package nodepost

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// Fix 4 item 1, rebuilt in fix 5 on the dedicated status check. A status
// check that reports the original mined refuses every new build: a fresh
// run, a prepared rerun, an uncommitted coin_freed rerun and the key-only
// rewrite. One that no configured source answers cleanly refuses with its own
// code. A fetched merkle path that local headers do not confirm is the same
// veto. None of them is ever settlement, and the strict spend checks never
// run on a refusal.
func TestReportedMinedOriginalRefusesEveryNewBuild(t *testing.T) {
	cases := []struct {
		name   string
		setup  func(*offlineCase)
		status OriginalStatus
		want   error
	}{
		{name: "fresh-reported", status: StatusMinedReported, want: ErrReportedMined},
		{name: "fresh-unconfirmed-path", setup: func(c *offlineCase) { setProof(t, c.n, c.original, 9, false) }, status: StatusClean, want: ErrReportedMined},
		{name: "fresh-no-clean-answer", status: StatusUnavailable, want: ErrStatusUnavailable},
		{name: "prepared-rerun", setup: func(c *offlineCase) { c.stopBeforeRelease(t) }, status: StatusMinedReported, want: ErrReportedMined},
		{name: "coin-freed-rerun", setup: func(c *offlineCase) { c.interruptAfter(t, recoveryFreed, multiSignedFixture(t, 3, 4, 3, 2)) }, status: StatusMinedReported, want: ErrReportedMined},
		{name: "key-only-rerun", setup: func(c *offlineCase) {
			if err := os.WriteFile(filepath.Join(c.dir, recoveryMarker), []byte("tm_fixture"), 0600); err != nil {
				t.Fatal(err)
			}
		}, status: StatusUnavailable, want: ErrStatusUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newOfflineCase(t)
			if tc.setup != nil {
				tc.setup(c)
			}
			c.n.status, c.n.statusAsked, c.spends.strict = tc.status, nil, nil
			before := c.journalBytes(t)
			signed := false
			id, err := c.p.ReplaceOfflineChecked(t.Context(), c.lock, "tm_fixture", signNew(multiSignedFixture(t, 2, 4, 3, 2), &signed),
				func(context.Context, Candidate) bool { return true })
			if id != "" || !errors.Is(err, tc.want) || err.Error() != tc.want.Error() || !errors.Is(err, ErrReplacement) || signed ||
				RecoveryInterrupted(c.dir) || len(c.spends.strict) != 0 || !bytes.Equal(before, c.journalBytes(t)) {
				t.Fatalf("id=%q err=%v signed=%v marker=%v checked=%v", id, err, signed, RecoveryInterrupted(c.dir), c.spends.strict)
			}
			if tc.name != "fresh-unconfirmed-path" && (len(c.n.statusAsked) != 1 || c.n.statusAsked[0] != c.original.TxID) {
				t.Fatalf("status check asked %v, want the journal txid once", c.n.statusAsked)
			}
			// The daemon never settles on the report.
			if err := c.p.Process(t.Context()); err != nil {
				t.Fatal(err)
			}
			if len(c.n.merged) != 0 || !c.p.Pending("tm_fixture") {
				t.Fatalf("a report settled the original: merged=%v", c.n.merged)
			}
		})
	}
}

// Fix 5: without a status checker nothing reports the original clean, so no
// new build starts; a clean answer lets the strict spend checks run.
func TestOfflineStatusCheckGatesSpendChecks(t *testing.T) {
	c := newOfflineCase(t)
	deps := c.n.deps()
	deps.Spends, deps.Status = c.spends, nil
	p := Open(c.dir, 2, deps)
	if id, err := p.ReplaceOffline(t.Context(), c.lock, "tm_fixture", refusePrepare(t)); id != "" || !errors.Is(err, ErrStatusUnavailable) || len(c.spends.strict) != 0 {
		t.Fatalf("no status checker: id=%q err=%v checked=%v", id, err, c.spends.strict)
	}
	reached := false
	_, err := c.p.ReplaceOffline(t.Context(), c.lock, "tm_fixture", func(context.Context, Candidate, *Candidate, bool) (func(context.Context, func(*Candidate) error) (Candidate, error), error) {
		reached = true
		return nil, errors.New("fixture stops before the wallet")
	})
	if !reached || !errors.Is(err, ErrReplacement) || len(c.spends.strict) != len(c.original.Funding) {
		t.Fatalf("clean status: reached=%v err=%v checked=%v", reached, err, c.spends.strict)
	}
}
