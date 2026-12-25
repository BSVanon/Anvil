package doctor

// UHRPLegacyID is the overlay.uhrp_legacy row: an info row (always ok) that
// counts current submits which admitted a legacy UHRP advert since start.
const UHRPLegacyID = "overlay.uhrp_legacy"

// UHRPLegacySummary is the row's summary while legacy_submits is above zero.
const UHRPLegacySummary = "an app still sends legacy UHRP adverts; they will be refused from v4"

// uhrpLegacySummary is the plain-words summary for an ok overlay.uhrp_legacy
// row with a positive count; any other row keeps its fixed summary.
func uhrpLegacySummary(id string, status Status, fields map[string]any, fixed string) string {
	if id == UHRPLegacyID && status == StatusOK && legacySubmitCount(fields["legacy_submits"]) > 0 {
		return UHRPLegacySummary
	}
	return fixed
}

// legacySubmitCount reads the row's count whether it was built in this process
// (int) or decoded from the admin API's JSON (float64).
func legacySubmitCount(value any) float64 {
	switch n := value.(type) {
	case int:
		return float64(n)
	case float64:
		return n
	}
	return 0
}
