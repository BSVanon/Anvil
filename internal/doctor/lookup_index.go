package doctor

import (
	"slices"

	"github.com/BSVanon/Anvil/internal/overlay/overlayctx"
)

const lookupIndexIncompleteID = "overlay.lookup_index_incomplete"
const codeLookupIndexIncomplete Code = "lookup_index_incomplete"

func lookupIndexIncompleteCheck() Definition {
	def := check("overlay", lookupIndexIncompleteID, "overlay runtime state is available",
		"warn when a built-in lookup index may be incomplete")
	def.Optional = true
	def.ReasonCodes = append(def.ReasonCodes, codeLookupIndexIncomplete)
	return def
}

func LookupIndexWarnings(incomplete bool) []Result {
	if !incomplete {
		return nil
	}
	return []Result{{ID: lookupIndexIncompleteID, Status: StatusWarn, Code: codeLookupIndexIncomplete,
		Summary: "a built-in lookup index may be incomplete"}}
}

// CodeDeclaredReindexRequired reports a declared index that needs rebuilding.
const CodeDeclaredReindexRequired Code = "declared_reindex_required"
const CodeAbandonmentCountUnavailable Code = "abandonment_count_unavailable"
const AbandonmentCountUnavailableSummary = "abandonment count unavailable"

func declaredReindexCheck() Definition {
	def := check("overlay", "overlay.declared_reindex", "at least one declared topic is loaded",
		"warn for each topic that needs reindexing", stringField("topic"))
	def.ReasonCodes = append(def.ReasonCodes, CodeDeclaredReindexRequired, CodeAbandonmentCountUnavailable)
	return def
}

const IndexCompletionPendingID = "overlay.index_completion_pending"
const codeIndexCompletionPending Code = "index_completion_pending"
const codeIndexCompletionUnreadable Code = "index_completion_unreadable"
const CodeIndexCompletionBuiltinWaiting Code = "builtin_lookup_unavailable"
const IndexCompletionBuiltinWaitingSummary = "index completion pending while a built-in topic lookup is not enabled"

func indexCompletionPendingCheck() Definition {
	def := check("overlay", IndexCompletionPendingID, "overlay runtime state is available",
		"warn while index completion is pending", intField("count"))
	def.Optional = true
	def.ReasonCodes = append(def.ReasonCodes, codeIndexCompletionPending, codeIndexCompletionUnreadable, CodeIndexCompletionBuiltinWaiting)
	return def
}

// ApplyIndexCompletion finalizes the completion observations after all probes.
func (r *Report) ApplyIndexCompletion(count, waiting int, readable, current bool) {
	if current && waiting == 0 {
		return
	}
	if !current {
		r.Results = slices.DeleteFunc(r.Results, func(row Result) bool {
			return row.ID == "overlay.declared_reindex" && row.Status == StatusOK
		})
	}
	warning := Result{Section: "overlay", ID: IndexCompletionPendingID, Status: StatusWarn, Code: codeIndexCompletionPending,
		Summary: overlayctx.IndexCompletionPending, Fields: map[string]any{"count": count + waiting}}
	if !readable {
		warning.Code, warning.Summary = codeIndexCompletionUnreadable, overlayctx.IndexCompletionUnreadable
		warning.Fields = nil
	} else if waiting > 0 {
		warning.Code, warning.Summary = CodeIndexCompletionBuiltinWaiting, IndexCompletionBuiltinWaitingSummary
	}
	r.Results = append(r.Results, warning)
	sortResults(r.Results)
}

const IndexCompletionAbandonedID = "overlay.index_completion_abandoned"
const IndexCompletionAbandonedSummary = "overlay index completion work was abandoned"
const codeIndexCompletionAbandoned Code = "index_completion_abandoned"
const codeIndexCompletionDamagedDeclared Code = "damaged_declared_record"
const codeIndexCompletionDamagedPrimary Code = "damaged_primary"
const codeIndexCompletionBookkeepingReset Code = "bookkeeping_reset"
const indexCompletionDamagedPrimarySummary = "overlay index completion found damaged stored data"
const indexCompletionBookkeepingResetSummary = "overlay index completion bookkeeping was reset"
const codeIndexCompletionAbandonmentUnreadable Code = "index_completion_abandonment_unreadable"

func indexCompletionAbandonedCheck() Definition {
	def := check("overlay", IndexCompletionAbandonedID, "overlay runtime state is available",
		"warn when index completion work was abandoned", intField("count"), intField("legacy_without_beef"))
	def.Optional = true
	def.ReasonCodes = append(def.ReasonCodes, codeIndexCompletionAbandoned, codeIndexCompletionAbandonmentUnreadable, codeIndexCompletionDamagedPrimary, codeIndexCompletionDamagedDeclared, codeIndexCompletionBookkeepingReset)
	return def
}

func IndexCompletionAbandonmentResult(count, legacyWithoutBEEF int) Result {
	result := Result{ID: IndexCompletionAbandonedID, Status: StatusOK, Fields: map[string]any{
		"count": count, "legacy_without_beef": legacyWithoutBEEF,
	}}
	if count > 0 {
		result.Status, result.Code, result.Summary = StatusWarn, codeIndexCompletionAbandoned, IndexCompletionAbandonedSummary
	}
	return result
}

func IndexCompletionDamageResult(count, legacyWithoutBEEF int, primary, declared, bookkeeping bool) Result {
	result := IndexCompletionAbandonmentResult(count, legacyWithoutBEEF)
	if count > 0 {
		switch {
		case bookkeeping:
			result.Code, result.Summary = codeIndexCompletionBookkeepingReset, indexCompletionBookkeepingResetSummary
		case declared:
			result.Code, result.Summary = codeIndexCompletionDamagedDeclared, indexCompletionDamagedPrimarySummary
		case primary:
			result.Code, result.Summary = codeIndexCompletionDamagedPrimary, indexCompletionDamagedPrimarySummary
		}
	}
	return result
}

func IndexCompletionAbandonmentUnreadableResult() Result {
	return Result{ID: IndexCompletionAbandonedID, Status: StatusWarn, Code: codeIndexCompletionAbandonmentUnreadable,
		Summary: AbandonmentCountUnavailableSummary}
}
