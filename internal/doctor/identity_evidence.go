package doctor

import "github.com/BSVanon/Anvil/internal/overlay/health"

const IdentityEvidenceID = "overlay.identity_evidence"

const identityEvidenceDisabledReason = "manager_disabled"

func identityEvidenceCheck() Definition {
	return check("overlay", IdentityEvidenceID, "identity evidence status is available",
		"report evidence reconciliation and outstanding rows to the operator. A disabled manager reports closed with manager_disabled",
		enumField("state", health.IdentityEvidenceClosed, health.IdentityEvidenceComplete, health.IdentityEvidenceFailed),
		enumField("reason", identityEvidenceDisabledReason),
		intField("paired"), intField("promoted"), intField("repaired"), intField("refused"),
		intField("pending_resolved"), intField("orphans"), intField("siblings_withheld"),
		intField("unkeyed"), intField("unresolved"), intField("permanently_unresolved"), intField("pending"),
		boolField("counts_readable"), intField("identity_rid_mismatch"), intField("stray_rvo"),
		intField("sweep_examined"), intField("sweep_removed"), intField("sweep_transient"),
		intField("cleanup_ids_cleaned"), intField("cleanup_siblings_withheld"),
		intField("cleanup_transient"), intField("cleanup_missing_revocation"))
}

func identityEvidenceResult(s health.IdentityEvidenceStatus) Result {
	if s.Disabled {
		return Result{ID: IdentityEvidenceID, Status: StatusSkipped, Code: CodeNotConfigured,
			Fields: map[string]any{"state": s.State, "reason": identityEvidenceDisabledReason}}
	}
	result := Result{ID: IdentityEvidenceID, Status: StatusOK, Summary: "identity evidence pass completed",
		Fields: map[string]any{
			"state": s.State, "paired": s.Paired, "promoted": s.Promoted, "repaired": s.Repaired,
			"refused": s.Refused, "pending_resolved": s.PendingResolved, "orphans": s.Orphans,
			"siblings_withheld": s.SiblingsWithheld, "unkeyed": s.Unkeyed,
			"unresolved": s.Unresolved, "permanently_unresolved": s.PermanentlyUnresolved,
			"pending": s.Pending, "counts_readable": s.CountsReadable, "identity_rid_mismatch": s.RIDMismatch, "stray_rvo": s.StrayRVO,
			"sweep_examined": s.Examined, "sweep_removed": s.Removed, "sweep_transient": s.Transient,
			"cleanup_ids_cleaned": s.CleanupIDsCleaned, "cleanup_siblings_withheld": s.CleanupSiblingsWithheld,
			"cleanup_transient": s.CleanupTransient, "cleanup_missing_revocation": s.CleanupMissingRevocation,
		}}
	switch {
	case s.State == health.IdentityEvidenceFailed:
		result.Status, result.Code, result.Summary = StatusFail, CodeUnavailable, "identity evidence pass failed"
	case s.State == health.IdentityEvidenceClosed:
		result.Status, result.Code, result.Summary = StatusWarn, CodeUnavailable, "identity evidence pass has not completed"
	case !s.CountsReadable:
		result.Status, result.Code, result.Summary = StatusWarn, CodeUnavailable, "identity evidence counts are unavailable"
	case s.CleanupMissingRevocation > 0:
		result.Status, result.Summary = StatusWarn, "identity cleanup found a dirty mark without revocation"
	case s.Transient > 0 || s.CleanupTransient > 0:
		result.Status, result.Summary = StatusWarn, "identity cleanup encountered transient errors"
	case s.Unresolved > 0 || s.Pending > 0 || s.Unkeyed > 0:
		result.Status, result.Summary = StatusWarn, "identity evidence has unresolved records"
	}
	return result
}
