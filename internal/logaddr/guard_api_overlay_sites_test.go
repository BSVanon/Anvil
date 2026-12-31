package logaddr

import (
	"go/ast"
	"go/token"
	"testing"
)

func TestLogPrivacyAPIOverlaySiteFixtures(t *testing.T) {
	checkExactLogSites(t, []exactLogSite{
		{logSite{"api/beef_refresh.go", "fetched BEEF validation error"}, `"error_class", errclass.ErrorClass(err)`, 1},
		{logSite{"api/beef_refresh.go", "refreshed BEEF validation error"}, `"error_class", errclass.ErrorClass(err)`, 1},
		{logSite{"api/content_serve_wire.go", "unknown [content] serve value: serving no content"}, ``, 1},
		{logSite{"api/feed_owner.go", "feed owner request failed"}, `"error_class", errclass.ErrorClass(err)`, 1},
		{logSite{"api/handlers_broadcast.go", "invalid broadcast BEEF"}, `"error_class", errclass.ErrorClass(err)`, 1},
		{logSite{"api/handlers_broadcast.go", "broadcast BEEF validation failed"}, `"error_class", errclass.ErrorClass(err)`, 1},
		{logSite{"api/handlers_broadcast.go", "ARC broadcast failed"}, `"error_class", errclass.ErrorClass(aerr)`, 1},
		{logSite{"api/handlers_private_home.go", "private home admission race cleanup failed"}, `"error_class", errclass.ErrorClass(revokeErr)`, 1},
		{logSite{"api/handlers_private_home.go", "private home revocation failed"}, `"error_class", errclass.ErrorClass(err)`, 1},
		{logSite{"api/payment_brc105_journal.go", "BRC-105 prefix journal compaction failed; it is retried on the next tick"}, `"error_class", errclass.ErrorClass(err)`, 1},
		{logSite{"api/payment_replay_recover.go", "message"}, `"error_class", errclass.ErrorClass(err)`, 1},
		{logSite{"api/payment_replay_recover.go", "direct-payment replay temporary-file cleanup failed"}, `"failures_so_far", failures, "error_class", errclass.ErrorClass(errPaymentReplayTempCleanup)`, 1},
		{logSite{"api/pool_owner.go", "pool owner request failed"}, `"error_class", errclass.ErrorClass(err)`, 1},
		{logSite{"api/queue_admin.go", "admin box list failed"}, `"error_class", errclass.ErrorClass(err)`, 1},
		{logSite{"api/queue_admin.go", "admin box change failed"}, `"error_class", errclass.ErrorClass(err)`, 1},
		{logSite{"api/queue_owner.go", "queue owner request failed"}, `"error_class", errclass.ErrorClass(err)`, 1},
		{logSite{"overlay/v3engine/declarations.go", "declared topic size cannot be counted"}, `"error_class", errclass.ErrorClass(err)`, 1},
		{logSite{"overlay/v3engine/declarations.go", "declared topic size counted"}, `"records", size.Outputs, "bytes", size.Bytes, "duration_ms", time.Since(started).Milliseconds()`, 1},
		{logSite{"overlay/v3engine/declarations.go", "declared topic boot rebuild incomplete"}, `"code", "declared_rebuild_incomplete", "duration_ms", duration.Milliseconds(), "error_class", errclass.ErrorClass(err)`, 1},
		{logSite{"overlay/v3engine/declarations.go", "declared topic boot rebuild complete"}, `"duration_ms", duration.Milliseconds()`, 1},
		{logSite{"overlay/v3engine/declared_quota.go", "declared topic storage near quota"}, `"used_percent", usedPercent`, 1},
		{logSite{"overlay/v3engine/gasp_graph_finalize.go", "GASP graph finalize error"}, `"topic", s.topic, "error_class", errclass.ErrorClass(err)`, 1},
	})

	const errClassField = `"error_class", errclass.ErrorClass(err)`
	const paymentFields = `"status", logStatus, "error_class", errclass.ErrorClass(err)`
	for _, fixture := range []struct {
		site logSite
		args []string
	}{
		{logSite{"api/payment.go", "BRC-105 payments are off"}, []string{
			errClassField + `, "reason", reason`,
			errClassField,
		}},
		{logSite{"api/payment_refusal.go", "direct payment rejected"}, []string{
			paymentFields + `, "code", paymentRefusalLogCode(refusal.code)`,
			paymentFields + `, "reason", reason`,
			paymentFields,
		}},
		{logSite{"overlay/v3engine/declarations.go", "declared topic refused"}, []string{
			`"code", declaredLookupInitCode`,
			`"code", declaredLookupInitCode`,
			`"code", declared.RefusalLogCode(refusal.Code)`,
		}},
	} {
		count := 0
		checkLogSites(t, []logSite{fixture.site}, func(t *testing.T, call *ast.CallExpr, site logSite, positions *token.FileSet) {
			count++
			if count > len(fixture.args) {
				t.Fatal("unexpected additional log call")
			}
			checkLogSiteArguments(t, call, positions, fixture.args[count-1])
		})
		if count != len(fixture.args) {
			t.Errorf("%v: found %d log calls, want %d", fixture.site, count, len(fixture.args))
		}
	}
}
