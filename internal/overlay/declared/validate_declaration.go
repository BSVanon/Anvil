package declared

import (
	"encoding/hex"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

var (
	managerNameRE = regexp.MustCompile(`^tm_[a-z0-9]+(?:_[a-z0-9]+)*$`)
	serviceNameRE = regexp.MustCompile(`^ls_[a-z0-9]+(?:_[a-z0-9]+)*$`)
	ruleNameRE    = regexp.MustCompile(`^[a-z0-9_]{1,32}$`)
	captureNameRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
)

// Leave 20 bytes of Linux NAME_MAX for the atomic writer's .json.<digits>.tmp suffix.
const maxDeclarationNameBytes = 235

// NameExceedsFileLimit reports whether name is too long for a declaration filename.
func NameExceedsFileLimit(name string) bool {
	return len(name) > maxDeclarationNameBytes
}

// IsManagerName reports whether name follows the declaration grammar's
// manager-name rule, including its byte limit.
func IsManagerName(name string) bool {
	return !NameExceedsFileLimit(name) && managerNameRE.MatchString(name)
}

// IsServiceName reports whether name follows the declaration grammar's
// lookup-service-name rule, including its byte limit.
func IsServiceName(name string) bool {
	return !NameExceedsFileLimit(name) && serviceNameRE.MatchString(name)
}

type lengthRange struct {
	known    bool
	min, max uint64
}

type captureInfo struct {
	typ         string
	optional    bool
	length      lengthRange
	normalize   string
	nestedDepth int
}

type scriptInfo struct {
	fieldsMin int
	fieldsMax int
	hasFields bool
	locking   bool
	slots     map[string]lengthRange
}

func validateDeclaration(ctx validationContext, d *Declaration) error {
	if d.MemberMatch == "" { // Only an absent member decodes to the zero value.
		d.MemberMatch = MemberMatchExact
	}
	if d.MemberMatch != MemberMatchExact && d.MemberMatch != MemberMatchCaseFold {
		return ctx.at("member_match").fail(CodeInvalid, "member_match must be exact or case_fold")
	}
	if !IsManagerName(d.Manager) {
		return ctx.at("manager").wrap(InvalidNameError())
	}
	if !IsServiceName(d.Service) {
		return ctx.at("service").wrap(InvalidNameError())
	}
	if d.Version == "" || len(d.Version) > maxMetadataString {
		return ctx.at("version").fail(CodeInvalid, "version must be 1..value bytes")
	}
	if d.Documentation == "" {
		return ctx.at("documentation").fail(CodeInvalid, "documentation is required")
	}
	if len(d.Documentation) > maxDocumentation {
		return ctx.at("documentation").fail(CodeCapExceeded, "documentation cap is value bytes")
	}
	if err := validateMetadata(ctx.at("metadata"), d.Metadata); err != nil {
		return err
	}
	if len(d.Admission.Rules) > maxRules {
		return ctx.at("admission", "rules").fail(CodeCapExceeded, "rules cap is value")
	}
	if len(d.Admission.Rules) == 0 {
		return ctx.at("admission", "rules").fail(CodeInvalid, "admission.rules must not be empty")
	}
	if d.Admission.Scan != "all_outputs" && d.Admission.Scan != "first_match" && d.Admission.Scan != "single_match" {
		return ctx.at("admission", "scan").fail(CodeInvalid, "admission.scan must be all_outputs, first_match, or single_match")
	}
	if d.Admission.AdmitOn != "" && d.Admission.AdmitOn != "local_mempool" && d.Admission.AdmitOn != "network_accepted" {
		return ctx.at("admission", "admit_on").fail(CodeInvalid, "admission.admit_on must be local_mempool or network_accepted")
	}
	if maximum := d.Admission.MaxTxBEEFBytes; maximum != nil && (*maximum < 1024 || *maximum > 64<<20) {
		return ctx.at("admission", "max_tx_beef_bytes").fail(CodeInvalid, "admission.max_tx_beef_bytes must be 1024..67108864")
	}
	if d.Admission.SpentInputs != "remove" && d.Admission.SpentInputs != "retain" {
		return ctx.at("admission", "spent_inputs").fail(CodeInvalid, "admission.spent_inputs must be remove or retain")
	}

	ruleNames := make(map[string]struct{}, len(d.Admission.Rules))
	allCaptures := make(map[string]captureInfo)
	totalCaptures, totalChecks, cryptoChecks := 0, 0, 0
	jsonCaptures, jsonPathSteps := 0, 0
	for i := range d.Admission.Rules {
		rule := &d.Admission.Rules[i]
		totalCaptures += len(rule.Captures)
		if totalCaptures > maxTotalCaptures {
			return ctx.at("admission", "rules", i, "captures").fail(CodeCapExceeded, "captures across all rules cap is value")
		}
		totalChecks += len(rule.Checks)
		if totalChecks > maxTotalChecks {
			return ctx.at("admission", "rules", i, "checks").fail(CodeCapExceeded, "checks across all rules cap is value")
		}
		for _, named := range rule.Captures {
			if named.Capture.Type == "json" || named.Capture.Type == "json_any" || named.Capture.Type == "typed_record" {
				jsonCaptures++
				if jsonCaptures > maxJSONCaptures {
					return ctx.at("admission", "rules", i, "captures").fail(CodeCapExceeded, "json-decoding captures across all rules cap is value")
				}
			}
			if named.Capture.From.JSONPath != nil {
				jsonPathSteps += len(*named.Capture.From.JSONPath)
				if jsonPathSteps > maxJSONPathSteps {
					return ctx.at("admission", "rules", i, "captures").fail(CodeCapExceeded, "json_path steps across all captures cap is value")
				}
			}
		}
		for _, check := range rule.Checks {
			if check.Op == "brc42_signature" || check.Op == "brc52_certificate" {
				cryptoChecks++
				if cryptoChecks > maxCryptoChecks {
					return ctx.at("admission", "rules", i, "checks").fail(CodeCapExceeded, "crypto checks across all rules cap is value")
				}
			}
		}
		if !ruleNameRE.MatchString(rule.Name) {
			return ctx.at("admission", "rules", i, "name").fail(CodeInvalid, "rule value name must match [a-z0-9_]{1,32}")
		}
		if _, exists := ruleNames[rule.Name]; exists {
			return ctx.at("admission", "rules", i, "name").fail(CodeInvalid, "rule name value is duplicated")
		}
		ruleNames[rule.Name] = struct{}{}
		captures, err := validateRule(ctx.at("admission", "rules", i), rule, d.MemberMatch)
		if err != nil {
			return err
		}
		for name, info := range captures {
			if previous, exists := allCaptures[name]; exists && (previous.typ != info.typ || previous.normalize != info.normalize) {
				return ctx.at("admission", "rules", i, "captures").fail(CodeInvalid, "capture value has inconsistent type or normalization across rules")
			}
			allCaptures[name] = info
		}
	}
	return validateLookup(ctx.at("lookup"), &d.Lookup, allCaptures)
}

func messageOf(err error) string {
	if typed, ok := err.(*Error); ok {
		return typed.Message
	}
	return err.Error()
}

func validateMetadata(ctx validationContext, m Metadata) error {
	stringsToCheck := []struct {
		name, value string
		required    bool
	}{
		{"name", m.Name, true},
		{"shortDescription", m.ShortDescription, true},
	}
	if m.Version != nil {
		stringsToCheck = append(stringsToCheck, struct {
			name, value string
			required    bool
		}{"version", *m.Version, false})
	}
	for _, item := range stringsToCheck {
		if (item.required || item.name == "version") && item.value == "" {
			return ctx.at(item.name).fail(CodeInvalid, "metadata.value is required")
		}
		if len(item.value) > maxMetadataString {
			return ctx.at(item.name).fail(CodeCapExceeded, "metadata string cap is value bytes (value)")
		}
	}
	for _, item := range []struct {
		name  string
		value *string
	}{{"iconURL", m.IconURL}, {"informationURL", m.InformationURL}} {
		if item.value == nil {
			continue
		}
		if len(*item.value) > maxMetadataURL {
			return ctx.at(item.name).fail(CodeCapExceeded, "metadata URL cap is value bytes (value)")
		}
		parsed, err := url.Parse(*item.value)
		if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
			return ctx.at(item.name).fail(CodeInvalid, "metadata.value must be an absolute https URL")
		}
	}
	return nil
}

func validateRule(ctx validationContext, rule *Rule, memberMatch MemberMatch) (map[string]captureInfo, error) {
	script, err := validateScript(ctx.at("script"), rule.Script)
	if err != nil {
		return nil, err
	}
	if rule.Satoshis != nil {
		if err := validateSatoshis(ctx.at("satoshis"), *rule.Satoshis); err != nil {
			return nil, err
		}
	}
	if len(rule.Captures) > maxCaptures {
		return nil, ctx.at("captures").fail(CodeCapExceeded, "captures per rule cap is value")
	}
	if rule.Captures == nil {
		return nil, ctx.at("captures").fail(CodeInvalid, "captures is required (use an empty object when none are needed)")
	}
	captures, err := validateCaptures(ctx.at("captures"), rule.Captures, script, rule.Admit, memberMatch)
	if err != nil {
		return nil, err
	}
	if err := validateCombinedTemplateCaps(ctx, rule); err != nil {
		return nil, err
	}
	if len(rule.Checks) > maxChecks {
		return nil, ctx.at("checks").fail(CodeCapExceeded, "checks per rule cap is value")
	}
	if rule.Checks == nil {
		return nil, ctx.at("checks").fail(CodeInvalid, "checks is required (use an empty array when none are needed)")
	}
	for i := range rule.Checks {
		if err := validateCheck(ctx.at("checks", i), &rule.Checks[i], captures, script); err != nil {
			return nil, err
		}
	}
	if err := validateAdmit(ctx.at("admit"), rule.Admit); err != nil {
		return nil, err
	}
	return captures, nil
}

func validateSatoshis(ctx validationContext, s Satoshis) error {
	if s.Eq != nil {
		if s.Min != nil || s.Max != nil {
			return ctx.at("eq").fail(CodeInvalid, "satoshis.eq cannot be combined with min or max")
		}
		return nil
	}
	if s.Min == nil || s.Max == nil {
		return ctx.at("min").fail(CodeInvalid, "satoshis requires eq or both min and max")
	}
	if *s.Min > *s.Max {
		return ctx.at("min").fail(CodeInvalid, "satoshis.min exceeds satoshis.max")
	}
	return nil
}

func decodeLowerHex(value string) ([]byte, error) {
	if value != strings.ToLower(value) {
		return nil, fmt.Errorf("hex must be lowercase")
	}
	decoded, err := hex.DecodeString(value)
	if err != nil {
		return nil, fmt.Errorf("invalid hex: %w", err)
	}
	return decoded, nil
}
