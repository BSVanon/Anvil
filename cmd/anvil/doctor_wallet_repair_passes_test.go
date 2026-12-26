package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
)

// fieldSnapshot is the reconcile snapshot read in the window after a new
// transaction reached a settled node that had been up for days, as an
// older client would receive it: the pass count since boot, no repair count.
const fieldWindowSnapshot = `{"enabled":true,"settled":false,"backlog":0,"stuck":0,"last_pass_unsettled":0,
"passes_completed":3463,"backfill_unsettled":0,"backfill_stuck":0,"backfill_passes":3463,"backfill_backlog":0,
"reorg_unsettled":0,"reorg_stuck":0,"stranded":0,"last_cycle_failed":false,"rechecking_after_restart":false,
"outstanding":0,"backfill_outstanding":0,"backfill_terminal":0}`

func repairSummary(t *testing.T, snapshot string, change func(*anvilwallet.ReconcileSnapshot)) anvilwallet.WalletSummary {
	t.Helper()
	s := settledSummary()
	if err := json.Unmarshal([]byte(snapshot), &s.Reconcile); err != nil {
		t.Fatal(err)
	}
	s.RepairActive = s.Reconcile.RepairActive()
	if change != nil {
		change(&s.Reconcile)
		s.RepairActive = s.Reconcile.RepairActive()
	}
	return s
}

func doctorRepairOutput(t *testing.T, s anvilwallet.WalletSummary) (int, string) {
	t.Helper()
	var issues int
	out := captureStdout(t, func() { issues = doctorWalletReport(&config.Config{}, &s, false) })
	return issues, out
}

// TestDoctorRepairWindowAfterANewTransactionDoesNotWarn: the field sequence's
// window (long uptime, nothing to examine, repair active) is no warning; once
// the wallet settles no repair line is left.
func TestDoctorRepairWindowAfterANewTransactionDoesNotWarn(t *testing.T) {
	window := repairSummary(t, fieldWindowSnapshot, nil)
	if !window.RepairActive {
		t.Fatal("the fixture must read as an active repair")
	}
	issues, out := doctorRepairOutput(t, window)
	if issues != 0 || strings.Contains(out, "not finished after") {
		t.Fatalf("issues=%d, the window warned: %q", issues, out)
	}
	settled := repairSummary(t, fieldWindowSnapshot, func(r *anvilwallet.ReconcileSnapshot) {
		r.Settled, r.PassesCompleted = true, 3465
	})
	issues, out = doctorRepairOutput(t, settled)
	if issues != 0 || strings.Contains(out, "wallet repair") {
		t.Fatalf("issues=%d, a settled wallet still shows a repair line: %q", issues, out)
	}
}

// TestDoctorRepairWarnsOnPassesSinceTheRepairBegan: a backlog left after
// three passes of this repair warns, whatever the passes since boot; fewer
// passes of this repair, or nothing left, do not.
func TestDoctorRepairWarnsOnPassesSinceTheRepairBegan(t *testing.T) {
	cases := []struct {
		name   string
		change func(*anvilwallet.ReconcileSnapshot)
		issues int
		want   string
		absent string
	}{
		{"backlog after three passes", func(r *anvilwallet.ReconcileSnapshot) {
			r.Backlog, r.Outstanding, r.RepairPasses = 12, 12, 3
		}, 1, "wallet repair is not finished after 3 passes (12 transactions left to examine)", ""},
		{"unsettled rows after three passes", func(r *anvilwallet.ReconcileSnapshot) {
			r.LastPassUnsettled, r.RepairPasses = 2, 5
		}, 1, "wallet repair is not finished after 5 passes (0 transactions left to examine)", ""},
		{"a backlog two passes into this repair", func(r *anvilwallet.ReconcileSnapshot) {
			r.Backlog, r.Outstanding, r.RepairPasses = 12, 12, 2
		}, 0, "wallet repair running; the first pass on a large wallet can take hours (12 transactions left to examine, 2 passes done)", "not finished after"},
		{"three passes with nothing left", func(r *anvilwallet.ReconcileSnapshot) { r.RepairPasses = 3 },
			0, "wallet repair running;", "not finished after"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			issues, out := doctorRepairOutput(t, repairSummary(t, fieldWindowSnapshot, tc.change))
			if issues != tc.issues || !strings.Contains(out, tc.want) || tc.absent != "" && strings.Contains(out, tc.absent) {
				t.Fatalf("issues=%d want %d, output %q (want %q, absent %q)", issues, tc.issues, out, tc.want, tc.absent)
			}
		})
	}
}
