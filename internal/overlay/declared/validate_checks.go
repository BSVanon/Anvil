package declared

import (
	"encoding/json"
	"regexp"
	"strings"
)

type checkFields uint32

const (
	checkA checkFields = 1 << iota
	checkB
	checkHex
	checkStr
	checkNum
	checkValues
	checkMin
	checkMax
	checkOf
	checkProtocol
	checkKeyID
	checkCounterparty
	checkData
	checkSignature
	checkDerived
	checkClass
	checkLenMin
	checkLenMax
	checkSegments
)

var protocolNameRE = regexp.MustCompile(`^[a-z0-9 ]+$`)

func validateCheck(check *Check, captures map[string]captureInfo, script scriptInfo) error {
	switch check.Op {
	case "eq":
		if err := allowedCheckFields(check, checkA|checkB|checkHex|checkStr|checkNum); err != nil {
			return err
		}
		left, err := requireCapture(check.A, "eq.a", captures)
		if err != nil {
			return err
		}
		rightForms := count(check.B != nil, check.Hex != nil, check.Str != nil, check.Num != nil)
		if rightForms != 1 {
			return fail(CodeInvalid, "eq requires exactly one of b, hex, str, or num")
		}
		if check.B != nil {
			right, err := requireCapture(check.B, "eq.b", captures)
			if err != nil {
				return err
			}
			if left.typ != right.typ && !(numericType(left.typ) && numericType(right.typ)) {
				return fail(CodeInvalid, "eq capture types are incompatible")
			}
			return nil
		}
		return validateLiteralForType(left.typ, check.Hex, check.Str, check.Num)
	case "in":
		if err := allowedCheckFields(check, checkA|checkValues); err != nil {
			return err
		}
		info, err := requireCapture(check.A, "in.a", captures)
		if err != nil {
			return err
		}
		if check.Values == nil || len(*check.Values) == 0 {
			return fail(CodeInvalid, "in.values must not be empty")
		}
		if len(*check.Values) > maxInValues {
			return fail(CodeCapExceeded, "in.values cap is %d", maxInValues)
		}
		for _, value := range *check.Values {
			if value.Number != nil {
				if !numericType(info.typ) {
					return fail(CodeInvalid, "in numeric value requires a numeric capture")
				}
				if err := validateNumberForType(*value.Number, info.typ); err != nil {
					return err
				}
			} else if value.String != nil {
				if !stringType(info.typ) {
					return fail(CodeInvalid, "in string value requires a textual capture")
				}
			}
		}
		return nil
	case "range":
		if err := allowedCheckFields(check, checkA|checkMin|checkMax); err != nil {
			return err
		}
		info, err := requireCapture(check.A, "range.a", captures)
		if err != nil {
			return err
		}
		if !numericType(info.typ) {
			return fail(CodeInvalid, "range requires a numeric capture")
		}
		return validateNumericBounds(check.Min, check.Max, info.typ, "range")
	case "len":
		if err := allowedCheckFields(check, checkA|checkMin|checkMax); err != nil {
			return err
		}
		if _, err := requireCapture(check.A, "len.a", captures); err != nil {
			return err
		}
		return validateNumericBounds(check.Min, check.Max, "uint_le", "len")
	case "present", "exactly_one_present":
		if err := allowedCheckFields(check, checkOf); err != nil {
			return err
		}
		if check.Of == nil || len(*check.Of) == 0 {
			return fail(CodeInvalid, "%s.of must not be empty", check.Op)
		}
		if check.Op == "exactly_one_present" && len(*check.Of) < 2 {
			return fail(CodeInvalid, "exactly_one_present.of requires at least two captures")
		}
		seen := make(map[string]struct{})
		for _, name := range *check.Of {
			info, exists := captures[name]
			if !exists {
				return fail(CodeInvalid, "%s references unknown capture %q", check.Op, name)
			}
			if !info.optional {
				return fail(CodeInvalid, "%s capture %q is not optional", check.Op, name)
			}
			if _, duplicate := seen[name]; duplicate {
				return fail(CodeInvalid, "%s repeats capture %q", check.Op, name)
			}
			seen[name] = struct{}{}
		}
		return nil
	case "hash160_eq":
		if err := allowedCheckFields(check, checkA|checkB); err != nil {
			return err
		}
		left, err := requireCapture(check.A, "hash160_eq.a", captures)
		if err != nil {
			return err
		}
		right, err := requireCapture(check.B, "hash160_eq.b", captures)
		if err != nil {
			return err
		}
		key := left.typ == "pubkey" || (left.typ == "bytes" && exactLength(left.length, 33))
		if !key || right.typ != "bytes" || !exactLength(right.length, 20) {
			return fail(CodeInvalid, "hash160_eq requires a pubkey or exactly 33-byte bytes capture and an exactly 20-byte bytes capture")
		}
		return nil
	case "brc42_signature":
		return validateBRC42(check, captures, script)
	case "brc52_certificate":
		if err := allowedCheckFields(check, checkA); err != nil {
			return err
		}
		info, err := requireCapture(check.A, "brc52_certificate.a", captures)
		if err != nil {
			return err
		}
		if info.typ != "certificate" {
			return fail(CodeInvalid, "brc52_certificate requires a certificate capture")
		}
		return nil
	case "ascii_shape":
		return validateASCIIShape(check, captures)
	default:
		return fail(CodeInvalid, "unknown check op %q", check.Op)
	}
}

func validateBRC42(check *Check, captures map[string]captureInfo, script scriptInfo) error {
	allowed := checkProtocol | checkKeyID | checkCounterparty | checkData | checkSignature | checkDerived
	if err := allowedCheckFields(check, allowed); err != nil {
		return err
	}
	if check.Protocol == nil || check.KeyID == nil || check.Counterparty == nil || check.Data == nil || check.Signature == nil || check.DerivedKeyEqualsLocking == nil {
		return fail(CodeInvalid, "brc42_signature requires protocol, key_id, counterparty, data, signature, and derived_key_equals_locking_key")
	}
	if err := validateProtocolRef(*check.Protocol, captures); err != nil {
		return err
	}
	if err := validateStringRef(*check.KeyID, captures); err != nil {
		return err
	}
	if !check.Counterparty.Anyone {
		info, exists := captures[check.Counterparty.Capture]
		if !exists || info.typ != "pubkey" {
			return fail(CodeInvalid, "brc42_signature counterparty must be anyone or a pubkey capture")
		}
	}
	if len(check.Data.Fields) != 2 || !fieldRangeGuaranteed(check.Data.Fields, script) {
		return fail(CodeInvalid, "brc42_signature data.fields must be an available half-open field range")
	}
	signature, exists := captures[*check.Signature]
	if !exists || signature.typ != "bytes" {
		return fail(CodeInvalid, "brc42_signature signature must be a bytes capture")
	}
	if *check.DerivedKeyEqualsLocking && !script.locking {
		return fail(CodeInvalid, "derived_key_equals_locking_key requires a pushdrop script")
	}
	return nil
}

func validateProtocolRef(ref ProtocolRef, captures map[string]captureInfo) error {
	if (ref.Literal == nil) == (ref.Capture == nil) {
		return fail(CodeInvalid, "protocol requires exactly one literal or capture")
	}
	if ref.Capture != nil {
		info, exists := captures[*ref.Capture]
		if !exists || info.typ != "wallet_protocol" {
			return fail(CodeInvalid, "protocol capture must have wallet_protocol type")
		}
		return nil
	}
	name := ref.Literal.Name
	if ref.Literal.SecurityLevel < 0 || ref.Literal.SecurityLevel > 2 || len(name) < 5 || len(name) > 400 || name != strings.TrimSpace(strings.ToLower(name)) || strings.Contains(name, "  ") || !protocolNameRE.MatchString(name) || strings.HasSuffix(name, " protocol") {
		return fail(CodeInvalid, "protocol literal does not follow go-sdk BRC-43 constraints")
	}
	return nil
}

func validateStringRef(ref StringRef, captures map[string]captureInfo) error {
	if (ref.Str == nil) == (ref.Capture == nil) {
		return fail(CodeInvalid, "key_id requires exactly one str or capture")
	}
	if ref.Str != nil {
		if len(*ref.Str) < 1 || len(*ref.Str) > 800 {
			return fail(CodeInvalid, "key_id literal must be 1..800 bytes")
		}
		return nil
	}
	info, exists := captures[*ref.Capture]
	if !exists || info.typ != "utf8" {
		return fail(CodeInvalid, "key_id capture must have utf8 type")
	}
	return nil
}

func allowedCheckFields(check *Check, allowed checkFields) error {
	if presentCheckFields(check)&^allowed != 0 {
		return fail(CodeInvalid, "%s has fields that do not belong to that op", check.Op)
	}
	return nil
}

func presentCheckFields(c *Check) checkFields {
	var fields checkFields
	values := []struct {
		present bool
		field   checkFields
	}{{c.A != nil, checkA}, {c.B != nil, checkB}, {c.Hex != nil, checkHex}, {c.Str != nil, checkStr}, {c.Num != nil, checkNum}, {c.Values != nil, checkValues}, {c.Min != nil, checkMin}, {c.Max != nil, checkMax}, {c.Of != nil, checkOf}, {c.Protocol != nil, checkProtocol}, {c.KeyID != nil, checkKeyID}, {c.Counterparty != nil, checkCounterparty}, {c.Data != nil, checkData}, {c.Signature != nil, checkSignature}, {c.DerivedKeyEqualsLocking != nil, checkDerived}, {c.Class != nil, checkClass}, {c.LenMin != nil, checkLenMin}, {c.LenMax != nil, checkLenMax}, {c.Segments != nil, checkSegments}}
	for _, value := range values {
		if value.present {
			fields |= value.field
		}
	}
	return fields
}

func requireCapture(name *string, field string, captures map[string]captureInfo) (captureInfo, error) {
	if name == nil || *name == "" {
		return captureInfo{}, fail(CodeInvalid, "%s is required", field)
	}
	info, exists := captures[*name]
	if !exists {
		return captureInfo{}, fail(CodeInvalid, "%s references unknown capture %q", field, *name)
	}
	return info, nil
}

func validateLiteralForType(typ string, hexValue, stringValue *string, number *json.Number) error {
	if hexValue != nil {
		if !bytesLike(typ) {
			return fail(CodeInvalid, "hex literal requires a bytes-like capture")
		}
		if _, err := decodeLowerHex(*hexValue); err != nil {
			return fail(CodeInvalid, "eq.hex must be lowercase hex")
		}
	}
	if stringValue != nil && !stringType(typ) {
		return fail(CodeInvalid, "str literal requires a textual capture")
	}
	if number != nil {
		if !numericType(typ) {
			return fail(CodeInvalid, "num literal requires a numeric capture")
		}
		return validateNumberForType(*number, typ)
	}
	return nil
}

func fieldRangeGuaranteed(fields []int, script scriptInfo) bool {
	if !script.hasFields || len(fields) != 2 {
		return false
	}
	for _, endpoint := range fields {
		if endpoint < -maxFields || endpoint > maxFields {
			return false
		}
	}
	for _, count := range []int{script.fieldsMin, script.fieldsMax} {
		start := normalizeEndpoint(fields[0], count)
		end := normalizeEndpoint(fields[1], count)
		if start < 0 || end < start || end > count {
			return false
		}
	}
	return true
}

func normalizeEndpoint(value, count int) int {
	if value < 0 {
		return count + value
	}
	return value
}

func exactLength(length lengthRange, value uint64) bool {
	return length.known && length.min == value && length.max == value
}

func stringType(typ string) bool {
	switch typ {
	case "utf8", "hex", "https_url", "p2pkh_address", "uint_text":
		return true
	default:
		return false
	}
}

func count(values ...bool) int {
	total := 0
	for _, value := range values {
		if value {
			total++
		}
	}
	return total
}
