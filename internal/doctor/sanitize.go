package doctor

import (
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/overlayctx"
)

var (
	absPathPattern     = regexp.MustCompile(`(^|[[:space:]"'=])/(?:[^/[:space:]]+/)*[^[:space:]]*`)
	fingerprintPattern = regexp.MustCompile(`(?i)sha256:[0-9a-f]{8,}`)
	commandPattern     = regexp.MustCompile(`(?i)(^|[[:space:]])(sudo|systemctl|chown|chmod)[[:space:]]|[[:space:]]--[a-z]`)
	safeLabelPattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:@+-]{0,127}$`)
	opaqueIDPattern    = regexp.MustCompile(`^[0-9a-f]{16}$`)
)

// RenewalErrorCodes is the closed, stable v3.9.0 vocabulary returned in
// gateway.certificate.last_renewal_error.
var RenewalErrorCodes = []string{
	"authorization", "configuration", "connection", "dns", "rate_limited",
	"storage", "timeout", "unknown",
}

// RenewalErrorCode maps an untrusted persisted ACME error to the closed code
// set. The original error is never copied into a result.
func RenewalErrorCode(raw string) string {
	lower := strings.ToLower(raw)
	switch {
	case raw == "":
		return ""
	case strings.Contains(lower, "rate") && strings.Contains(lower, "limit"):
		return "rate_limited"
	case strings.Contains(lower, "timeout") || strings.Contains(lower, "deadline"):
		return "timeout"
	case strings.Contains(lower, "dns") || strings.Contains(lower, "no such host"):
		return "dns"
	case strings.Contains(lower, "unauthor") || strings.Contains(lower, "forbidden") || strings.Contains(lower, "challenge"):
		return "authorization"
	case strings.Contains(lower, "connect") || strings.Contains(lower, "network") || strings.Contains(lower, "tls"):
		return "connection"
	case strings.Contains(lower, "permission") || strings.Contains(lower, "read-only") || strings.Contains(lower, "write"):
		return "storage"
	case strings.Contains(lower, "config") || strings.Contains(lower, "tos") || strings.Contains(lower, "prompt"):
		return "configuration"
	default:
		return "unknown"
	}
}

// PublicSummary remains available to callers that need to normalize a single
// diagnostic. Serialized doctor results do not trust caller summaries at all;
// they use fixedSummary below.
func PublicSummary(raw string) string {
	value := strings.TrimSpace(strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, raw))
	value = strings.Join(strings.Fields(value), " ")
	if value == "" {
		return "no details"
	}
	if len(value) > 160 || absPathPattern.MatchString(value) || fingerprintPattern.MatchString(value) || commandPattern.MatchString(value) || unsafeURL(value) {
		return "details redacted"
	}
	return value
}

func unsafeURL(value string) bool {
	for _, token := range strings.Fields(value) {
		separator := strings.Index(token, "://")
		if separator < 0 {
			continue
		}
		start := strings.LastIndexAny(token[:separator], "([{'\"=") + 1
		u, err := url.Parse(strings.Trim(token[start:], "(),.;"))
		if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "" {
			return true
		}
	}
	return false
}

// SanitizeResult validates one result without an injected secret set.
func SanitizeResult(input Result) (Result, bool) {
	return sanitizeResult(input, nil)
}

func sanitizeResult(input Result, secretVariants []secretVariant) (Result, bool) {
	def, ok := definition(input.ID)
	if !ok {
		return Result{}, false
	}
	if containsKnownSecret(input, secretVariants) {
		return replacementResult(def, CodeRedacted), true
	}
	if !validStatus(input.Status) || !validCode(def, input.Status, input.Code) {
		return replacementResult(def, CodeInvalidResult), true
	}
	schemas := make(map[string]FieldSchema, len(def.Fields))
	for _, field := range def.Fields {
		schemas[field.Name] = field
	}
	fields := make(map[string]any, len(input.Fields))
	for key, value := range input.Fields {
		schema, allowed := schemas[key]
		if !allowed {
			return replacementResult(def, CodeInvalidResult), true
		}
		safe, valid := sanitizeTypedField(schema, value)
		if !valid {
			return replacementResult(def, CodeInvalidResult), true
		}
		fields[key] = safe
	}
	if len(fields) == 0 {
		fields = nil
	}
	code := input.Code
	if input.Status == StatusSkipped && code == "" {
		code = CodeUnavailable
	}
	summary := fixedSummary(input.Status)
	if def.ID == IndexCompletionPendingID && input.Status == StatusWarn {
		switch code {
		case codeIndexCompletionPending:
			summary = overlayctx.IndexCompletionPending
		case codeIndexCompletionUnreadable:
			summary = overlayctx.IndexCompletionUnreadable
		case CodeIndexCompletionBuiltinWaiting:
			summary = IndexCompletionBuiltinWaitingSummary
		}
	}
	if def.ID == "overlay.declared_reindex" && code == CodeAbandonmentCountUnavailable {
		summary = AbandonmentCountUnavailableSummary
	}
	if def.ID == IndexCompletionAbandonedID {
		switch code {
		case codeIndexCompletionAbandoned:
			summary = IndexCompletionAbandonedSummary
		case codeIndexCompletionDamagedPrimary:
			summary = indexCompletionDamagedPrimarySummary
		case codeIndexCompletionBookkeepingReset:
			summary = indexCompletionBookkeepingResetSummary
		}
	}
	if def.ID == NodePostID {
		summary = NodePostSummary(code, fields)
	}
	if def.ID == CertGatePaymentsID {
		summary = CertGatePaymentsSummary
	}
	if def.ID == DeclaredAdvertRetentionID && input.Status == StatusWarn {
		switch fields["refusal_code"] {
		case "advert_retention_uninitialized":
			summary = "repair refused declarations before withdrawing their advertisements"
		case "advert_retention_unavailable":
			summary = "repair advertisement retention before withdrawing advertisements"
		}
	}
	if def.ID == "federation.advert_url" && input.Status == StatusWarn {
		switch fields["paused_reason"] {
		case AdvertJournalUnavailableReason:
			summary = AdvertJournalUnavailableSummary
		case AdvertFundingReason:
			summary = AdvertFundingSummary
		case AdvertFundingUnconfirmedReason:
			summary = AdvertFundingUnconfirmedSummary
		}
	}
	// An empty gateway allowlist passes this check only with explicit closure.
	if def.ID == "gateway.allowed_peers" && input.Status == StatusOK && fields["count"] == 0 {
		summary = "closed mesh, no member peers yet"
	}
	summary = gatewayPublicURLSummary(def.ID, input.Status, fields, uhrpLegacySummary(def.ID, input.Status, fields, summary))
	if def.ID == "version.latest_release" {
		if automatic, _ := fields["automatic"].(bool); automatic {
			eligibleAt, _ := fields["eligible_at"].(string)
			summary = UpgradeAdvice(true, eligibleAt)
		}
	}
	return Result{
		Section: def.Section, ID: def.ID, Status: input.Status, Code: code,
		Summary: summary, Fields: fields,
	}, true
}

func replacementResult(def Definition, code Code) Result {
	return Result{
		Section: def.Section, ID: def.ID, Status: StatusWarn, Code: code,
		Summary: fixedSummary(StatusWarn),
	}
}

func fixedSummary(status Status) string {
	switch status {
	case StatusOK:
		return "check passed"
	case StatusWarn:
		return "check needs attention"
	case StatusFail:
		return "check failed"
	case StatusSkipped:
		return "check skipped"
	case StatusRootOnly:
		return "check requires a root observation"
	default:
		return "check needs attention"
	}
}

func validStatus(status Status) bool {
	switch status {
	case StatusOK, StatusWarn, StatusFail, StatusSkipped, StatusRootOnly:
		return true
	default:
		return false
	}
}

func validCode(def Definition, status Status, code Code) bool {
	if code == "" {
		return true
	}
	if status == StatusSkipped && code != CodeNotApplicable && code != CodeNotConfigured && code != CodeUnavailable &&
		!(def.ID == WatchSiteVersionID && watchUnavailableCode(code)) {
		return false
	}
	for _, allowed := range def.ReasonCodes {
		if code == allowed {
			return true
		}
	}
	return false
}

func sanitizeTypedField(schema FieldSchema, value any) (any, bool) {
	if value == nil {
		return nil, schema.Nullable
	}
	var safe any
	var ok bool
	switch schema.Type {
	case FieldBool:
		safe, ok = value.(bool)
	case FieldInteger:
		safe, ok = nonNegativeInteger(value)
	case FieldNumber:
		safe, ok = nonNegativeNumber(value)
	case FieldString:
		text, textOK := value.(string)
		if textOK {
			safe, ok = safeString(text)
		}
	case FieldStringArray:
		if values, valid := value.([]string); valid {
			safe, ok = safeStringArray(values)
		}
	case FieldLogTemplate:
		text, textOK := value.(string)
		if textOK {
			safe, ok = safeLogTemplate(text)
		}
	case FieldHost:
		text, textOK := value.(string)
		if textOK {
			safe, ok = safeHost(text)
		}
	case FieldEndpoint:
		text, textOK := value.(string)
		if textOK {
			safe, ok = safeEndpoint(text)
		}
	case FieldIPArray:
		safe, ok = safeIPArray(value)
	case FieldOpaqueID:
		if text, isString := value.(string); isString && opaqueIDPattern.MatchString(text) {
			safe, ok = text, true
		}
	case FieldTimestamp:
		text, textOK := value.(string)
		if textOK {
			parsed, err := time.Parse(time.RFC3339, text)
			if err == nil {
				safe, ok = parsed.UTC().Format(time.RFC3339), true
			}
		}
	}
	if !ok || len(schema.Enum) == 0 {
		return safe, ok
	}
	text, textOK := safe.(string)
	if !textOK {
		return nil, false
	}
	for _, allowed := range schema.Enum {
		if text == allowed {
			return text, true
		}
	}
	return nil, false
}
