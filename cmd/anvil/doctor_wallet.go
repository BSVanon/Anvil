package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
)

// doctorWalletTimeout bounds the one summary call. The toolbox sums each
// basket's spendable outputs in storage, so a large wallet needs a while.
const doctorWalletTimeout = 20 * time.Second

// doctorWalletMaxBody caps the summary and its bounded funding details.
const doctorWalletMaxBody = 1 << 20

// doctorRepairPassesBeforeWarn is how many reconciler passes completed since
// the repair became active it may take before an unfinished one is an issue.
const doctorRepairPassesBeforeWarn = 3

// doctorRepairNothingLeftPasses is how many passes since the repair became
// active a wallet with nothing left to examine may take to settle before
// that is an issue. The normal window after a new wallet transaction lasts
// until the next cycle and needs one or two passes (the loop runs a cycle
// every interval, 5 minutes by default, and a pass over young rows settles
// at once; the field window read 3463 -> 3465), and a pass is never faster
// than the 2 second busy pause. Twelve is several times the field window,
// so it is never reached by a wallet that settles, and a wallet that cannot
// save its settled state (the node logs it every cycle) reaches it within
// about half a minute of busy cycles.
const doctorRepairNothingLeftPasses = 12

// fetchWalletSummary reads GET /wallet/summary. It returns nil on any fault.
func fetchWalletSummary(apiURL, token string) *anvilwallet.WalletSummary {
	url := apiURL + "/wallet/summary?funding=details"
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := operatorClientFor(url, doctorWalletTimeout).Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, doctorWalletMaxBody+1))
	if err != nil || len(body) > doctorWalletMaxBody {
		return nil
	}
	var summary anvilwallet.WalletSummary
	if json.Unmarshal(body, &summary) != nil {
		return nil
	}
	return &summary
}

// doctorWalletChecks reads the operator summary with funding diagnostics.
func doctorWalletChecks(cfg *config.Config, apiURL, token string, storageHasFiles bool) int {
	summary := fetchWalletSummary(apiURL, token)
	if summary == nil {
		warn("wallet summary unavailable: check the node log, then run the doctor again")
		return 0
	}
	return doctorWalletReport(cfg, summary, storageHasFiles)
}

// doctorStorageHasFiles uses the live storage report's latest unexpired file.
func doctorStorageHasFiles(response map[string]interface{}) bool {
	for _, result := range doctorOperatorResults(response) {
		if result.ID == "storage.draining" && result.Status == doctor.StatusOK {
			lastExpiry, _ := result.Fields["last_expiry"].(float64)
			return lastExpiry > float64(time.Now().Unix())
		}
	}
	return false
}

// doctorWalletReport prints the checks for one summary.
//
// A wallet issue only ever turns the doctor's exit code to 1. For
// "sudo anvil upgrade" and the automatic update that records the run as
// installed with warnings: it never rolls back, holds or retries
// (cmd/anvil/upgrade_auto_install.go, upgrade_auto_run.go).
func doctorWalletReport(cfg *config.Config, s *anvilwallet.WalletSummary, storageHasFiles bool) int {
	issues := 0
	var transactions int64
	for _, n := range s.Transactions {
		transactions += n
	}
	pass("wallet responding: %d baskets, %d transactions", len(s.Balances), transactions)

	balance := s.Balances["default"]
	atLeast := ""
	for _, basket := range s.Partial {
		if basket == "default" {
			atLeast = "at least " // more outputs than one summary reads
		}
	}
	spenders := walletSpenders(cfg, storageHasFiles)
	switch {
	case s.RepairActive:
		pass("wallet balance: %s%d sats in the default basket, not yet checked against the chain (wallet repair is not finished)", atLeast, balance)
	case balance > 0:
		pass("wallet balance: %s%d sats", atLeast, balance)
	case len(spenders) == 0:
		fmt.Println("  ℹ wallet has 0 sats — nothing on this node spends from it")
	default:
		warn("wallet has 0 sats — %s spend from it — run: sudo anvil info to get your funding address", strings.Join(spenders, ", "))
	}
	doctorBondDisplay(cfg, s.Balances["bond"])
	if s.Unfundable.Count > 0 {
		warn("wallet.funding: %d default-basket outputs (%d sats) cannot be used for funding although storage marks them spendable", s.Unfundable.Count, s.Unfundable.Satoshis)
		for _, detail := range s.LegacyScans {
			switch detail.State {
			case anvilwallet.LegacyScanIdentity:
				warn("wallet.funding: %s is unspent at the identity address and the next wallet scan will sweep it", detail.Outpoint)
			case anvilwallet.LegacyScanSpent:
				warn("wallet.funding: %s is spent on chain and the next wallet scan will remove the record", detail.Outpoint)
			case anvilwallet.LegacyScanElsewhere:
				warn("wallet.funding: %s is unspent at %s and this wallet cannot sign for it. Operator action is required", detail.Outpoint, detail.Address)
			default:
				warn("wallet.funding: chain status for legacy scanned output %s is unresolved", detail.Outpoint)
			}
		}
		issues++
	} else {
		pass("wallet.funding: all spendable default-basket outputs can be used for funding")
	}

	rec := s.Reconcile
	if !rec.Enabled {
		warn("wallet reconciler is disabled: the wallet's pending transactions are not checked against the chain")
		issues++
	}
	if s.RepairActive && rec.RecheckingAfterRestart {
		pass("wallet repair re-checking after restart; backfill has %d transactions left (%d backfill passes done)%s", rec.BackfillBacklog, rec.BackfillPasses, doctorTerminalNote(rec, rec.BackfillOutstanding))
	}
	if s.RepairActive && !rec.RecheckingAfterRestart && !doctorRepairUnfinished(rec) && !doctorRepairStalled(rec) {
		pass("wallet repair running; the first pass on a large wallet can take hours (%d transactions left to examine, %d passes done)%s", rec.Backlog, rec.RepairPasses, doctorTerminalNote(rec, rec.Outstanding))
	}
	if s.RepairActive && !rec.RecheckingAfterRestart && doctorRepairUnfinished(rec) {
		warn("wallet repair is not finished after %d passes (%d transactions left to examine)%s", rec.RepairPasses, rec.Backlog, doctorTerminalNote(rec, rec.Outstanding))
		issues++
	}
	if s.RepairActive && !rec.RecheckingAfterRestart && doctorRepairStalled(rec) {
		warn("wallet repair has nothing left to examine but has not settled after %d passes; its settled state may not be saving (see the node log)", rec.RepairPasses)
		issues++
	}
	if rec.LastCycleFailed {
		warn("the wallet reconciler's last cycle failed")
		issues++
	}
	if rec.Stuck > 0 {
		warn("%d wallet transactions stay unresolved after repeated passes", rec.Stuck)
		issues++
	}
	if rec.Stranded > 0 {
		pass("%d coins are stranded behind dead transactions (report only)", rec.Stranded)
	}
	if rec.Totals.FailedLive > 0 {
		pass("%d wallet transactions marked failed are mined or seen on chain (report only)", rec.Totals.FailedLive)
	}
	return issues
}

// doctorRepairUnfinished reports whether an active repair is unfinished:
// the passes completed since it became active (not since boot) reached the
// limit, and rows are still left to examine or unsettled. A wallet with
// none left, such as one a new transaction only just unsettled, is not.
func doctorRepairUnfinished(rec anvilwallet.ReconcileSnapshot) bool {
	if rec.RepairPasses < doctorRepairPassesBeforeWarn {
		return false
	}
	return doctorRepairRowsLeft(rec)
}

// doctorRepairRowsLeft reports whether rows are left to examine or unsettled.
func doctorRepairRowsLeft(rec anvilwallet.ReconcileSnapshot) bool {
	return rec.Backlog > 0 || rec.LastPassUnsettled > 0 || rec.BackfillUnsettled > 0 || rec.ReorgUnsettled > 0
}

// doctorRepairStalled reports whether an active repair with nothing left to
// examine has still not settled after doctorRepairNothingLeftPasses passes:
// not a window after a new transaction, but a wallet whose settled state
// does not hold (for example its marker does not save).
func doctorRepairStalled(rec anvilwallet.ReconcileSnapshot) bool {
	return rec.RepairPasses >= doctorRepairNothingLeftPasses && !doctorRepairRowsLeft(rec)
}

// doctorTerminalNote adds the real backlog to a repair line once the
// backfill holds terminal failed transactions: those it skips, and the
// transactions still to examine. Without terminal rows the line is as
// before.
func doctorTerminalNote(rec anvilwallet.ReconcileSnapshot, outstanding int64) string {
	if rec.BackfillTerminal <= 0 {
		return ""
	}
	return fmt.Sprintf("; %d still to examine, %d failed transactions are terminal and skipped", outstanding, rec.BackfillTerminal)
}
