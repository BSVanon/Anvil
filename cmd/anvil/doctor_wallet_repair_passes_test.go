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

// TestDoctorRepairWarnsWhenNothingLeftYetNeverSettles: an active repair with
// nothing left to examine that has not settled after the larger pass count
// warns (the settled marker not saving looks like this); just under it, and
// the field window, do not.
func TestDoctorRepairWarnsWhenNothingLeftYetNeverSettles(t *testing.T) {
	nothingLeft := func(passes uint64) func(*anvilwallet.ReconcileSnapshot) {
		return func(r *anvilwallet.ReconcileSnapshot) { r.RepairPasses = passes }
	}
	issues, out := doctorRepairOutput(t, repairSummary(t, fieldWindowSnapshot, nothingLeft(doctorRepairNothingLeftPasses)))
	want := "wallet repair has nothing left to examine but has not settled after 12 passes; its settled state may not be saving, or a reorg check was refused (see the node log)"
	if issues != 1 || !strings.Contains(out, want+"\n") || strings.Contains(out, "wallet repair running") || strings.Contains(out, "not finished after") {
		t.Fatalf("issues=%d, output %q lacks %q", issues, out, want)
	}
	issues, out = doctorRepairOutput(t, repairSummary(t, fieldWindowSnapshot, nothingLeft(doctorRepairNothingLeftPasses-1)))
	if issues != 0 || strings.Contains(out, "has not settled") || !strings.Contains(out, "wallet repair running") {
		t.Fatalf("one pass under the threshold: issues=%d, output %q", issues, out)
	}
	issues, out = doctorRepairOutput(t, repairSummary(t, fieldWindowSnapshot, nothingLeft(2)))
	if issues != 0 || strings.Contains(out, "has not settled") {
		t.Fatalf("the field window: issues=%d, output %q", issues, out)
	}
	rowsLeft := repairSummary(t, fieldWindowSnapshot, func(r *anvilwallet.ReconcileSnapshot) { r.RepairPasses, r.Backlog = 40, 5 })
	if _, out = doctorRepairOutput(t, rowsLeft); strings.Contains(out, "has not settled") || !strings.Contains(out, "not finished after 40 passes") {
		t.Fatalf("rows left keep the original line: %q", out)
	}
}

// TestDoctorRepairRowsLeftIgnoresStuckRows: a settled wallet with a stuck
// row keeps that row in the pass's unsettled count, so a new transaction's
// window must not read it as rows left; each pass's own stuck count is
// taken off, and more than 16 stuck rows exclude none.
func TestDoctorRepairRowsLeftIgnoresStuckRows(t *testing.T) {
	stuck := repairSummary(t, fieldWindowSnapshot, func(r *anvilwallet.ReconcileSnapshot) {
		r.RepairPasses, r.LastPassUnsettled, r.Stuck = 3, 1, 1
	})
	issues, out := doctorRepairOutput(t, stuck)
	if issues != 1 || strings.Contains(out, "not finished after") || !strings.Contains(out, "1 wallet transactions stay unresolved") {
		t.Fatalf("a stuck row in the window: issues=%d, output %q", issues, out)
	}
	for name, change := range map[string]func(*anvilwallet.ReconcileSnapshot){
		"backfill": func(r *anvilwallet.ReconcileSnapshot) { r.BackfillUnsettled, r.BackfillStuck = 2, 2 },
		"reorg":    func(r *anvilwallet.ReconcileSnapshot) { r.ReorgUnsettled, r.ReorgStuck = 1, 1 },
	} {
		s := repairSummary(t, fieldWindowSnapshot, func(r *anvilwallet.ReconcileSnapshot) { r.RepairPasses = 3; change(r) })
		if _, out := doctorRepairOutput(t, s); strings.Contains(out, "not finished after") {
			t.Fatalf("%s stuck rows counted as rows left: %q", name, out)
		}
	}
	tooMany := repairSummary(t, fieldWindowSnapshot, func(r *anvilwallet.ReconcileSnapshot) {
		r.RepairPasses, r.LastPassUnsettled, r.Stuck = 3, 20, 20
	})
	if _, out := doctorRepairOutput(t, tooMany); !strings.Contains(out, "not finished after 3 passes") {
		t.Fatalf("more than 16 stuck rows exclude none: %q", out)
	}
}

// TestDoctorRepairWarnsOnBackfillAndReorgRowsLeft: the backfill's and the
// reorg pass's unsettled rows, which are not in the backlog, keep a repair
// unfinished after three passes; one of them stuck beside another that is not
// still counts the one that is not.
func TestDoctorRepairWarnsOnBackfillAndReorgRowsLeft(t *testing.T) {
	cases := map[string]func(*anvilwallet.ReconcileSnapshot){
		"backfill": func(r *anvilwallet.ReconcileSnapshot) { r.BackfillUnsettled = 4 },
		"reorg":    func(r *anvilwallet.ReconcileSnapshot) { r.ReorgUnsettled = 1 },
		"backfill beside a stuck one": func(r *anvilwallet.ReconcileSnapshot) {
			r.BackfillUnsettled, r.BackfillStuck = 3, 2
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			s := repairSummary(t, fieldWindowSnapshot, func(r *anvilwallet.ReconcileSnapshot) { r.RepairPasses = 3; change(r) })
			issues, out := doctorRepairOutput(t, s)
			if issues != 1 || !strings.Contains(out, "wallet repair is not finished after 3 passes (0 transactions left to examine)") {
				t.Fatalf("issues=%d, output %q", issues, out)
			}
		})
	}
}
