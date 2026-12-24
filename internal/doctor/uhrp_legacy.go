package doctor

// UHRPLegacyID is the overlay.uhrp_legacy row: an info row (always ok) that
// counts current submits which admitted a legacy UHRP advert since start.
const UHRPLegacyID = "overlay.uhrp_legacy"

// UHRPLegacySummary is the row's summary while legacy_submits is above zero.
const UHRPLegacySummary = "an app still sends legacy UHRP adverts; they will be refused from v4"

// uhrpLegacySummary is the plain-words summary for an ok overlay.uhrp_legacy
// row with a positive count; any other row keeps its fixed summary.
func uhrpLegacySummary(id string, status Status, fields map[string]any, fixed string) string {
	if n, _ := fields["legacy_submits"].(int); id == UHRPLegacyID && status == StatusOK && n > 0 {
		return UHRPLegacySummary
	}
	return fixed
}
