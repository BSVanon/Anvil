package logaddr

import "testing"

func TestLogPrivacySmallPackageSites(t *testing.T) {
	checkExactLogSites(t, []exactLogSite{
		{logSite{"beefnorm/beefnorm.go", "stored BEEF does not hold its keyed transaction; using its implicit subject"}, ``, 1},
		{logSite{"counters/store.go", "traffic counters are not being saved"}, `"error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"feeds/feeds.go", "feed publish failed"}, `"error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"gossip/acme_relay.go", "failed to encode ACME challenge for replication"}, `"error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"gossip/allowlist.go", "mesh peer identity did not match advertisement"}, ``, 1},
		{logSite{"gossip/manager_seed.go", "seed peer refused by allowed_peers, backing off"}, `"endpoint", logaddr.URLHost(endpoint), "retry_in", delay`, 1},
		{logSite{"gossip/manager_seed.go", "seed peer connected"}, ``, 1},
		{logSite{"gossip/network_gate.go", "mesh peer closed: it did not prove its BSV network in time"}, `"reason", networkProofReason`, 1},
		{logSite{"gossip/manager_connect.go", "mesh peer frame handler panicked; frame dropped and peer closed"}, `"inbound", inbound`, 1},
		{logSite{"gossip/manager_connect.go", "mesh peer detach after handler panic also panicked"}, `"inbound", inbound`, 1},
		{logSite{"headers/health.go", "header broke a header rule and was kept (observe mode: [bsv] header_rules_enforce = false)"}, `"height", first.height, "rule", strings.Join(rules, ","), "in_batch", len(hs), "violations", total`, 1},
		{logSite{"mempool/watcher.go", "watch hit"}, ``, 1},
		{logSite{"mempool/watcher.go", "watch spend"}, ``, 1},
		{logSite{"overlay/bootstrap.go", "failed to build SHIP script"}, `"error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"overlay/bootstrap.go", "failed to register SHIP"}, `"error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"overlay/bootstrap.go", "overlay: self-registered SHIP"}, ``, 1},
		{logSite{"overlay/directory_ship_origin.go", "overlay cleanup: expired entry"}, `"last_seen_unix", seen.Unix()`, 1},
		{logSite{"overlay/directory_ship_origin.go", "overlay cleanup: stale local entry"}, ``, 1},
		{logSite{"overlay/federation/advertisement_outputs.go", "federation: advertiser: skipped advertisement record whose output is gone"}, `"protocol", protocol`, 1},
		{logSite{"overlay/health/health.go", "overlay lookup indexing failed"}, `"error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"overlay/storage/migrate.go", "migrate: skipping unparseable legacy key"}, ``, 1},
		{logSite{"overlay/storage/migrate.go", "migrate: skipping unparseable legacy value: %s"}, `netguard.ErrorClass(err)`, 1},
		{logSite{"overlay/storage/migrate.go", "migrate: lookup backfill failed: %s"}, `netguard.ErrorClass(err)`, 1},
		{logSite{"spendwatch/counters.go", "spend watch: a provider's claimed spend did not verify, so it counts as no answer from that provider"}, `"provider", txsource.ProviderLabel(provider), "error_class", errclass.ErrorClass(err), "panic", verificationPanicText(err)`, 2},
		{logSite{"spendwatch/watch.go", "spend poll failed"}, `"error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"store/leveldb.go", "leveldb corrupted, attempting recovery"}, `"error_class", errclass.ErrorClass(err)`, 1},
		{logSite{"store/leveldb.go", "leveldb recovery failed"}, `"error_class", errclass.ErrorClass(err)`, 1},
		{logSite{"store/leveldb.go", "leveldb recovered successfully"}, ``, 1},
		{logSite{"txsource/folder.go", "txsource: local tx file exceeds the configured size cap, refusing to read it"}, `"size", size, "max", s.maxBytes`, 1},
		{logSite{"txsource/proof_each.go", "txsource: provider gave no usable proof"}, `"provider", ProviderLabel(c.name), "error_class", netguard.ErrorClass(err)`, 1},
		{logSite{"txsource/providers_raw.go", "txsource: provider's raw tx bytes did not hash to the requested txid"}, `"provider", ProviderLabel(c.name), "code", "hash_mismatch"`, 2},
	})
}
