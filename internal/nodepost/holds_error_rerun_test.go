package nodepost

import (
	"context"
	"testing"
)

// A coin_freed or replacement_signed rerun whose holds read-back fails
// (false, as AdvertOriginalHolds answers on any read error or a failed wallet
// open) skips the eligibility check, so it runs finish-only: it never builds
// or saves a new replacement.
func TestRerunWithFailedHoldsReadIsFinishOnly(t *testing.T) {
	for _, stage := range []recoveryStage{recoveryFreed, recoverySigned} {
		t.Run(string(stage), func(t *testing.T) {
			c := newOfflineCase(t)
			c.interruptAfter(t, stage, multiSignedFixture(t, 3, 4, 3, 2))
			c.spends.refused[c.original.Funding[2]] = true
			signed := false
			id, err := c.p.ReplaceOfflineChecked(t.Context(), c.lock, "tm_fixture", signNew(multiSignedFixture(t, 2, 4, 3, 2), &signed),
				func(context.Context, Candidate) bool { return false })
			status, _, _ := c.p.Status("tm_fixture")
			t.Logf("rerun id=%q err=%v signed=%v strictChecks=%v journalReplacement=%q", id, err, signed, c.spends.strict, status.Replacement)
			if signed || status.Replacement != "" {
				t.Fatalf("a rerun at %s with a failed holds read built and saved a new replacement with no eligibility check", stage)
			}
		})
	}
}
