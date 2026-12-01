package declared

import (
	"encoding/hex"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

var (
	managerNameRE = regexp.MustCompile(`^tm_[a-z]+(?:_[a-z]+)*$`)
	serviceNameRE = regexp.MustCompile(`^ls_[a-z]+(?:_[a-z]+)*$`)
	ruleNameRE    = regexp.MustCompile(`^[a-z0-9_]{1,32}$`)
	captureNameRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
)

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

func validateDeclaration(d *Declaration) error {
	if !managerNameRE.MatchString(d.Manager) || len(d.Manager) > 50 {
		return fail(CodeBadName, "manager %q does not follow BRC-87", d.Manager)
	}
	if !serviceNameRE.MatchString(d.Service) || len(d.Service) > 50 {
		return fail(CodeBadName, "service %q does not follow BRC-87", d.Service)
	}
	if d.Version == "" || len(d.Version) > maxMetadataString {
		return fail(CodeInvalid, "version must be 1..%d bytes", maxMetadataString)
	}
	if d.Documentation == "" {
		return fail(CodeInvalid, "documentation is required")
	}
	if len(d.Documentation) > maxDocumentation {
		return fail(CodeCapExceeded, "documentation cap is %d bytes", maxDocumentation)
	}
	if err := validateMetadata(d.Metadata); err != nil {
		return err
	}
	if len(d.Admission.Rules) > maxRules {
		return fail(CodeCapExceeded, "rules cap is %d", maxRules)
	}
	if len(d.Admission.Rules) == 0 {
		return fail(CodeInvalid, "admission.rules must not be empty")
	}
	if d.Admission.Scan != "all_outputs" && d.Admission.Scan != "first_match" {
		return fail(CodeInvalid, "admission.scan must be all_outputs or first_match")
	}
	if d.Admission.SpentInputs != "remove" && d.Admission.SpentInputs != "retain" {
		return fail(CodeInvalid, "admission.spent_inputs must be remove or retain")
	}

	ruleNames := make(map[string]struct{}, len(d.Admission.Rules))
	allCaptures := make(map[string]captureInfo)
	totalCaptures, totalChecks, cryptoChecks := 0, 0, 0
	jsonCaptures, jsonPathSteps := 0, 0
	for i := range d.Admission.Rules {
		rule := &d.Admission.Rules[i]
		totalCaptures += len(rule.Captures)
		if totalCaptures > maxTotalCaptures {
			return fail(CodeCapExceeded, "captures across all rules cap is %d", maxTotalCaptures)
		}
		totalChecks += len(rule.Checks)
		if totalChecks > maxTotalChecks {
			return fail(CodeCapExceeded, "checks across all rules cap is %d", maxTotalChecks)
		}
		for _, named := range rule.Captures {
			if named.Capture.Type == "json" || named.Capture.Type == "json_any" || named.Capture.Type == "typed_record" {
				jsonCaptures++
				if jsonCaptures > maxJSONCaptures {
					return fail(CodeCapExceeded, "json-decoding captures across all rules cap is %d", maxJSONCaptures)
				}
			}
			if named.Capture.From.JSONPath != nil {
				jsonPathSteps += len(*named.Capture.From.JSONPath)
				if jsonPathSteps > maxJSONPathSteps {
					return fail(CodeCapExceeded, "json_path steps across all captures cap is %d", maxJSONPathSteps)
				}
			}
		}
		for _, check := range rule.Checks {
			if check.Op == "brc42_signature" || check.Op == "brc52_certificate" {
				cryptoChecks++
				if cryptoChecks > maxCryptoChecks {
					return fail(CodeCapExceeded, "crypto checks across all rules cap is %d", maxCryptoChecks)
				}
			}
		}
		if !ruleNameRE.MatchString(rule.Name) {
			return fail(CodeInvalid, "rule %d name must match [a-z0-9_]{1,32}", i)
		}
		if _, exists := ruleNames[rule.Name]; exists {
			return fail(CodeInvalid, "rule name %q is duplicated", rule.Name)
		}
		ruleNames[rule.Name] = struct{}{}
		captures, err := validateRule(rule)
		if err != nil {
			return fail(errorCode(err), "rule %q: %v", rule.Name, messageOf(err))
		}
		for name, info := range captures {
			if previous, exists := allCaptures[name]; exists && (previous.typ != info.typ || previous.normalize != info.normalize) {
				return fail(CodeInvalid, "capture %q has inconsistent type or normalization across rules", name)
			}
			allCaptures[name] = info
		}
	}
	return validateLookup(&d.Lookup, allCaptures)
}

func messageOf(err error) string {
	if typed, ok := err.(*Error); ok {
		return typed.Message
	}
	return err.Error()
}

func validateMetadata(m Metadata) error {
	stringsToCheck := []struct {
		name, value string
		required    bool
	}{
		{"metadata.name", m.Name, true},
		{"metadata.shortDescription", m.ShortDescription, true},
	}
	if m.Version != nil {
		stringsToCheck = append(stringsToCheck, struct {
			name, value string
			required    bool
		}{"metadata.version", *m.Version, false})
	}
	for _, item := range stringsToCheck {
		if (item.required || item.name == "metadata.version") && item.value == "" {
			return fail(CodeInvalid, "%s is required", item.name)
		}
		if len(item.value) > maxMetadataString {
			return fail(CodeCapExceeded, "metadata string cap is %d bytes (%s)", maxMetadataString, item.name)
		}
	}
	for _, item := range []struct {
		name  string
		value *string
	}{{"metadata.iconURL", m.IconURL}, {"metadata.informationURL", m.InformationURL}} {
		if item.value == nil {
			continue
		}
		if len(*item.value) > maxMetadataURL {
			return fail(CodeCapExceeded, "metadata URL cap is %d bytes (%s)", maxMetadataURL, item.name)
		}
		parsed, err := url.Parse(*item.value)
		if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
			return fail(CodeInvalid, "%s must be an absolute https URL", item.name)
		}
	}
	return nil
}

func validateRule(rule *Rule) (map[string]captureInfo, error) {
	script, err := validateScript(rule.Script)
	if err != nil {
		return nil, err
	}
	if rule.Satoshis != nil {
		if err := validateSatoshis(*rule.Satoshis); err != nil {
			return nil, err
		}
	}
	if len(rule.Captures) > maxCaptures {
		return nil, fail(CodeCapExceeded, "captures per rule cap is %d", maxCaptures)
	}
	if rule.Captures == nil {
		return nil, fail(CodeInvalid, "captures is required (use an empty object when none are needed)")
	}
	captures, err := validateCaptures(rule.Captures, script, rule.Admit)
	if err != nil {
		return nil, err
	}
	if err := validateCombinedTemplateCaps(rule); err != nil {
		return nil, err
	}
	if len(rule.Checks) > maxChecks {
		return nil, fail(CodeCapExceeded, "checks per rule cap is %d", maxChecks)
	}
	if rule.Checks == nil {
		return nil, fail(CodeInvalid, "checks is required (use an empty array when none are needed)")
	}
	for i := range rule.Checks {
		if err := validateCheck(&rule.Checks[i], captures, script); err != nil {
			return nil, fail(errorCode(err), "check %d: %v", i, messageOf(err))
		}
	}
	if err := validateAdmit(rule.Admit); err != nil {
		return nil, err
	}
	return captures, nil
}

func validateSatoshis(s Satoshis) error {
	if s.Eq != nil {
		if s.Min != nil || s.Max != nil {
			return fail(CodeInvalid, "satoshis.eq cannot be combined with min or max")
		}
		return nil
	}
	if s.Min == nil || s.Max == nil {
		return fail(CodeInvalid, "satoshis requires eq or both min and max")
	}
	if *s.Min > *s.Max {
		return fail(CodeInvalid, "satoshis.min exceeds satoshis.max")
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
