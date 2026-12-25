package main

import (
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
)

// TestDoctorRepairLinesShowTheRealBacklog is item 5: once the backfill holds
// terminal failed transactions, each repair line adds the transactions
// still to examine and the terminal count, after the figures it always
// showed. With none, the lines are as before.
func TestDoctorRepairLinesShowTheRealBacklog(t *testing.T) {
	repair := func(change func(*anvilwallet.ReconcileSnapshot)) anvilwallet.WalletSummary {
		s := settledSummary()
		s.RepairActive, s.Reconcile.Settled = true, false
		change(&s.Reconcile)
		return s
	}
	cases := []struct {
		name   string
		s      anvilwallet.WalletSummary
		issues int
		want   string
	}{
		{"running", repair(func(r *anvilwallet.ReconcileSnapshot) {
			r.Backlog, r.Outstanding, r.BackfillTerminal, r.PassesCompleted = 86313, 400, 85900, 2
		}), 0, "wallet repair running; the first pass on a large wallet can take hours (86313 transactions left to examine, 2 passes done); 400 still to examine, 85900 failed transactions are terminal and skipped"},
		{"unfinished", repair(func(r *anvilwallet.ReconcileSnapshot) {
			r.Backlog, r.Outstanding, r.BackfillTerminal, r.PassesCompleted = 900, 12, 880, 3
		}), 1, "wallet repair is not finished after 3 passes (900 transactions left to examine); 12 still to examine, 880 failed transactions are terminal and skipped"},
		{"restart", repair(func(r *anvilwallet.ReconcileSnapshot) {
			r.RecheckingAfterRestart, r.BackfillBacklog, r.BackfillPasses = true, 53014, 0
			r.BackfillOutstanding, r.Outstanding, r.BackfillTerminal = 14, 700, 53000
		}), 0, "wallet repair re-checking after restart; backfill has 53014 transactions left (0 backfill passes done); 14 still to examine, 53000 failed transactions are terminal and skipped"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var issues int
			out := captureStdout(t, func() { issues = doctorWalletReport(&config.Config{}, &tc.s, false) })
			if issues != tc.issues || !strings.Contains(out, tc.want+"\n") {
				t.Fatalf("issues=%d want %d, output %q lacks %q", issues, tc.issues, out, tc.want)
			}
		})
	}
	plain := repair(func(r *anvilwallet.ReconcileSnapshot) { r.Backlog, r.Outstanding, r.PassesCompleted = 42, 42, 1 })
	out := captureStdout(t, func() { doctorWalletReport(&config.Config{}, &plain, false) })
	if !strings.Contains(out, "(42 transactions left to examine, 1 passes done)\n") || strings.Contains(out, "terminal") {
		t.Fatalf("a wallet with no terminal rows changed its repair line: %q", out)
	}
}
