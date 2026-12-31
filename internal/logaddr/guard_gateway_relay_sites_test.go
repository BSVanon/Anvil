package logaddr

import "testing"

func TestLogPrivacyGatewayRelaySites(t *testing.T) {
	checkExactLogSites(t, []exactLogSite{
		{logSite{"gateway/allowlist.go", "gateway sites file invalid, keeping last good snapshot"}, `"source", source, "error_class", errclass.ErrorClass(err), "reason", errclass.Reason(err)`, 1},
		{logSite{"gateway/allowlist.go", "gateway sites file lists api_host as a domain entry, ignoring it"}, ``, 1},
		{logSite{"gateway/content_directory.go", "gateway directory map fetch failed"}, ``, 1},
		{logSite{"gateway/ipcert_issuance.go", "message"}, `"error_class", errclass.ErrorClass(err), "reason", reason`, 1},
		{logSite{"gateway/register.go", "gateway certificate revocation cleanup failed"}, `"error_class", errclass.ErrorClass(err), "reason", errclass.Reason(err)`, 1},
		{logSite{"gateway/scope_index_build.go", "content index: an origin's latest version is unavailable; trying again"}, `"error_class", errclass.ErrorClass(err), "reason", reason`, 1},
		{logSite{"gateway/scope_index_build.go", "content index: origin's last scan is not rooted within its current version roots; dropping it until rescanned"}, ``, 1},
		{logSite{"gateway/scope_index_build.go", "content index: origin's latest version rolled back; dropping its stale scope until rescanned"}, ``, 1},
		{logSite{"gateway/scope_index_build.go", "content index: origin refused, its scope does not fit under the index cap"}, `"outpoints_cap", x.cfg.maxOutpoints`, 1},
		{logSite{"gateway/scope_limits.go", "gateway content scope truncated"}, `"limit", name, "value", value`, 1},
		{logSite{"gateway/site.go", "gateway latest version lookup failed"}, `"error_class", errclass.ErrorClass(err)`, 1},
		{logSite{"gateway/site.go", "gateway content fetch failed"}, `"error_class", errclass.ErrorClass(err)`, 1},
		{logSite{"gateway/site_paths.go", "gateway latest version lookup failed"}, `"error_class", errclass.ErrorClass(err)`, 1},
		{logSite{"gateway/site_paths.go", "gateway site map fetch failed"}, ``, 1},
		{logSite{"gateway/site_paths.go", "gateway content fetch failed"}, `"error_class", errclass.ErrorClass(err)`, 3},
		{logSite{"gateway/versioned.go", "gateway version not found"}, `"error_class", errclass.ErrorClass(err), "reason", reason`, 1},
		{logSite{"gateway/versioned.go", "gateway version lookup failed"}, `"error_class", errclass.ErrorClass(err), "reason", errclass.Reason(err)`, 1},
		{logSite{"gateway/versioned.go", "gateway content fetch failed"}, `"error_class", errclass.ErrorClass(err)`, 1},
		{logSite{"sidecar/forward.go", "sidecar forward failed"}, `"stage", stage, "error_class", errorClass`, 1},
		{logSite{"sidecar/health.go", "sidecar health check failed"}, `"detail", message`, 1},
		{logSite{"sidecar/scoped.go", "sidecar scoped call"}, `"method", scopedMethod(r.Method), "route", route.Pattern, "status", scopedStatusLabel(status), "stream", stream`, 1},
		{logSite{"txrelay/arc.go", "broadcaster cooling down"}, `"provider_index", index + 1, "reason", cooldownLogReason(reason, status), "http_status", status`, 1},
		{logSite{"txrelay/broadcast.go", "mempool admit"}, `"size", len(rawBytes)`, 1},
		{logSite{"txrelay/broadcast.go", "mempool admit raw"}, `"size", len(raw)`, 1},
		{logSite{"txrelay/broadcast.go", "ARC: extended format unavailable, sending raw tx"}, `"error_class", errclass.ErrorClass(efErr), "reason", rawFallbackReason(efErr)`, 1},
		{logSite{"txrelay/sdk_adapter.go", "ARC: extended format unavailable, sending raw tx"}, `"error_class", errclass.ErrorClass(efErr), "reason", rawFallbackReason(efErr)`, 1},
		{logSite{"txrelay/sdk_propagation.go", "external propagation queue full; transaction remains locally admitted"}, `"skipped", count`, 1},
		{logSite{"txrelay/sdk_propagation.go", "ARC propagation failed (admission unaffected)"}, `"error_class", errclass.ErrorClass(arcErr)`, 1},
	})
}

func TestLogPrivacyARCPropagationReasonSelection(t *testing.T) {
	checkExactLogSites(t, []exactLogSite{
		{logSite{"txrelay/sdk_propagation.go", "message"}, `"reason", arcPropagationLogReason(arcResult)`, 1},
	})
}
