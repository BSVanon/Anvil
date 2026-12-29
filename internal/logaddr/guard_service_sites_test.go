package logaddr

import (
	"go/ast"
	"go/token"
	"testing"
)

type exactLogSite struct {
	site        logSite
	arguments   string
	occurrences int
}

// Check each repaired diagnostic, including every caller of the variadic
// channel and proof logging helpers. The module scan checks caller data flow.
func TestLogPrivacyServiceSiteFixtures(t *testing.T) {
	checkExactLogSites(t, []exactLogSite{
		{logSite{"api/beef_refresh.go", "cached BEEF refresh panicked"}, `"panic_type", fmt.Sprintf("%T", p), "stack", logaddr.PanicStack(string(debug.Stack()))`, 1},
		{logSite{"capbox/toll_sweep.go", "capbox: periodic toll binding sweep failed: %v"}, `netguard.ErrorClass(err)`, 1},
		{logSite{"channels/restart.go", "channel proof no longer matches the header chain; the channel awaits confirmation until it does"}, ``, 1},
		{logSite{"channels/retire.go", "terminal channel record not retired; retrying"}, `"error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"channels/scheduler.go", "channel close broadcast failed; retrying next block"}, `"error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"channels/scheduler.go", "channel close broadcast failed; retrying"}, `"error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"channels/scheduler_recheck.go", "channel deposit status not rechecked"}, `"error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"channels/scheduler_recheck.go", "channel with an accepted update still awaits its deposit confirmation"}, `"error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"channels/store.go", "channel record durability is uncertain; the channel refuses changes until the node restarts"}, `"error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"content/seq.go", "content pinned version unavailable"}, `"error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"content/seq.go", "content version fetch failed"}, `"error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"content/seq.go", "content version inscription not found"}, `"error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"content/seq.go", "content version lookup failed"}, `"error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"content/seq.go", "content version not found"}, `"error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"content/serve.go", "content block fetch failed"}, `"error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"content/serve.go", "content inscription parse failed"}, `"error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"content/serve.go", "content transaction fetch failed"}, `"error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"content/txid_verify.go", "content: fetched tx bytes did not hash to requested txid"}, `"source", source, "code", "hash_mismatch"`, 1},
		{logSite{"content/txid_verify.go", "content: fetched tx bytes failed to decode"}, `"source", source, "code", "decode_failed"`, 1},
		{logSite{"ordtrack/chain.go", "cannot watch a tracked tip"}, `"error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"ordtrack/chain.go", "rolled back links of a tracked origin"}, `"links", len(removed), "reason", reason`, 1},
		{logSite{"ordtrack/chain.go", "tracked origin reached its link cap; later links are refused"}, `"cap", maxLinks`, 1},
		{logSite{"ordtrack/credential.go", "tip update not recorded"}, `"error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"ordtrack/origins.go", "tracked origin not confirmed yet"}, `"error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"ordtrack/origins.go", "tracked origin refused"}, `"error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"ordtrack/reorg.go", "best-chain reconciliation failed"}, `"error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"ordtrack/reorg.go", "removed a tracked origin whose block left the best chain"}, ``, 1},
		{logSite{"ordtrack/tracker.go", "candidate spend not recorded"}, `"error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"ordtrack/tracker_query.go", "check version history anchors failed"}, `"error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"ordtrack/tracker_query.go", "read version history failed"}, `"error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"spv/fetcher.go", "fetched BEEF on demand"}, `"block", blockHeight, "size", len(beefBytes), "source", source`, 1},
		{logSite{"spv/fetcher_proofcheck.go", "spv: a provider proof's block hash is not in this node's headers"}, `"provider", proof.Source, "code", "header_unavailable", "error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"spv/fetcher_proofcheck.go", "spv: could not read this node's header root to check a provider proof"}, `"provider", proof.Source, "height", h, "code", "header_unreadable", "error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"spv/fetcher_providers.go", "spv: local tx folder bytes did not hash to requested txid"}, `"source", "tx_folder", "code", "hash_mismatch"`, 2},
		{logSite{"spv/validate.go", "SPV BEEF parse failed"}, `"error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"spv/validate.go", "SPV BEEF serialization failed"}, `"error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"spv/validate.go", "SPV BEEF verification failed"}, `"error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"wallet/deposit.go", "internalize: BEEF validated"}, `"spv_verified", result.Confidence == spv.ConfidenceSPVVerified, "unconfirmed", result.Confidence == spv.ConfidenceUnconfirmed`, 1},
		{logSite{"wallet/deposit.go", "wallet deposit conflict"}, ``, 1},
		{logSite{"wallet/deposit_records.go", "invalid wallet deposit record amount"}, ``, 1},
		{logSite{"wallet/reconcile_backfill_rows.go", "wallet reconcile cursor not marked"}, `"error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"wallet/reconcile_backfill_rows.go", "wallet reconcile dead record not written"}, `"error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"wallet/reconcile_backfill_rows.go", "wallet reconcile outputs not read"}, `"error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"wallet/reconcile_cycle.go", "wallet reconcile decision"}, `"row", rowNumber(decision.row)`, 1},
		{logSite{"wallet/reconcile_relinquish.go", "wallet reconcile output not relinquished"}, `"vout", output.Vout, "error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"wallet/reconcile_relinquish.go", "wallet reconcile relinquish not read back"}, `"error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"wallet/reconcile_sweep.go", "wallet reconcile re-post got no clear answer"}, ``, 1},
		{logSite{"wallet/reconcile_sweep.go", "wallet reconcile re-post time not written"}, `"error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"wallet/reconcile_sweep.go", "wallet reconcile re-posted a sweep"}, `"accepted", result.Result == wdk.PostedTxIDResultSuccess`, 1},
		{logSite{"wallet/scan_hooks.go", "auto-scan failed"}, `"error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"wallet/scanner_prepare.go", "scanner: internalized UTXO"}, ``, 1},
		{logSite{"wallet/services.go", "wallet transaction is still waiting for broadcaster acceptance"}, ``, 2},
		{logSite{"wallet/services.go", "wallet transaction post panicked"}, `"panic_type", panicType, "stack", logaddr.PanicStack(string(stack))`, 2},
		{logSite{"wallet/services.go", "wallet transaction refused by broadcaster"}, ``, 1},
	})
}

func checkExactLogSites(t *testing.T, fixtures []exactLogSite) {
	t.Helper()
	var sites []logSite
	arguments := make(map[logSite]string)
	occurrences := make(map[logSite]int)
	for _, fixture := range fixtures {
		sites = append(sites, fixture.site)
		arguments[fixture.site] = fixture.arguments
		occurrences[fixture.site] = fixture.occurrences
	}
	checkLogSites(t, sites, func(t *testing.T, call *ast.CallExpr, site logSite, positions *token.FileSet) {
		checkLogSiteArguments(t, call, positions, arguments[site])
		occurrences[site]--
	})
	for _, site := range sites {
		if remaining := occurrences[site]; remaining != 0 {
			t.Errorf("%s/%s: diagnostic occurrence count differs by %d", site.file, site.message, remaining)
		}
	}
}
