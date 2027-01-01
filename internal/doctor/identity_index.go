package doctor

import "github.com/BSVanon/Anvil/internal/overlay/health"

const IdentityIndexID = "overlay.identity_index"

func identityIndexCheck() Definition {
	return check("overlay", IdentityIndexID, "identity index status is available",
		"report identity index pass progress and aggregate counts to the operator",
		enumField("state", health.IdentityIndexClosed, health.IdentityIndexUnconverted, health.IdentityIndexConverting,
			health.IdentityIndexVerifying, health.IdentityIndexRetrying, health.IdentityIndexDirty, health.IdentityIndexReady),
		enumField("outcome", "not_run", "complete", "incomplete"),
		intField("rules"), intField("converted"), intField("indexed"), intField("rewritten"),
		intField("cleared"), intField("clear_refused"), intField("removed"), intField("unreadable"),
		intField("unpaired"), intField("transient"), intField("conflicts"), intField("write_refused"), intField("next_retry_seconds"),
		intField("replayed_after_spend"), intField("revelation_revoked"), intField("not_identity"), intField("refused"),
		intField("gone"), intField("revocations"), intField("withheld"), boolField("counts_readable"))
}

func identityIndexResult(s health.IdentityIndexStatus) Result {
	result := Result{ID: IdentityIndexID, Status: StatusOK, Summary: "identity index is ready",
		Fields: map[string]any{
			"state": s.State, "outcome": s.Outcome, "rules": s.Rules,
			"converted": s.Converted, "indexed": s.Indexed, "rewritten": s.Rewritten,
			"cleared": s.Cleared, "clear_refused": s.ClearRefused, "removed": s.Removed,
			"unreadable": s.Unreadable, "unpaired": s.Unpaired, "transient": s.Transient,
			"conflicts": s.Conflicts, "write_refused": s.WriteRefused, "next_retry_seconds": s.NextRetrySeconds,
			"replayed_after_spend": s.ReplayWithheld, "revelation_revoked": s.RevokedWithheld,
			"not_identity": s.NotIdentity, "refused": s.Refused,
			"gone": s.Gone, "revocations": s.Revocations, "withheld": s.Withheld, "counts_readable": s.CountsReadable,
		}}
	if s.State != health.IdentityIndexReady || !s.CountsReadable {
		result.Status, result.Code, result.Summary = StatusWarn, CodeUnavailable, "identity index pass or counts are incomplete"
	}
	return result
}
