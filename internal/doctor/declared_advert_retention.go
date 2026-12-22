package doctor

import (
	"slices"

	"github.com/BSVanon/Anvil/internal/overlay/declared/operations"
)

const DeclaredAdvertRetentionID = "overlay.declared_advert_retention"

func declaredAdvertRetentionCheck() Definition {
	def := check("overlay", DeclaredAdvertRetentionID, "a declaration is retained or retention storage is unavailable",
		"warn when advertisements are retained or withdrawal is paused", stringField("topic"), stringField("refusal_code"))
	def.Optional = true
	return def
}

func DeclaredAdvertRetentionResults(dir string, state operations.State, bootUnavailable bool) []Result {
	if dir == "" {
		return nil
	}
	warnings := operations.AdvertRetentionWarnings(dir, state)
	if bootUnavailable && !slices.ContainsFunc(warnings, func(warning operations.AdvertRetentionWarning) bool {
		return warning.Topic == ""
	}) {
		warnings = append(warnings, operations.AdvertRetentionWarning{Code: operations.AdvertRetentionUnavailable})
	}
	var results []Result
	for _, warning := range warnings {
		result := Result{ID: DeclaredAdvertRetentionID, Status: StatusWarn,
			Summary: "advertisement withdrawal is paused",
			Fields:  map[string]any{"refusal_code": warning.Code}}
		if warning.Topic != "" {
			result.Fields["topic"] = warning.Topic
			result.Summary = "declared topic advertisements are retained"
		}
		results = append(results, result)
	}
	return results
}
