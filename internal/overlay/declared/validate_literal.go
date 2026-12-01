package declared

import (
	"bytes"
	"encoding/json"
)

func validateTypedLiteral(literal TypedLiteral, typ, context string) error {
	forms := count(literal.Hex != nil, literal.Str != nil, literal.Num != nil, len(literal.JSON) != 0)
	if forms != 1 {
		return fail(CodeInvalid, "%s must select exactly one of hex, str, num, or json", context)
	}
	if literal.Hex != nil {
		if typ != "" && !bytesLike(typ) {
			return fail(CodeInvalid, "%s hex does not match capture type %q", context, typ)
		}
		if _, err := decodeLowerHex(*literal.Hex); err != nil {
			return fail(CodeInvalid, "%s hex must be lowercase hex", context)
		}
		return nil
	}
	if literal.Str != nil {
		if typ != "" && !stringType(typ) {
			return fail(CodeInvalid, "%s str does not match capture type %q", context, typ)
		}
		return nil
	}
	if literal.Num != nil {
		if typ != "" && !numericType(typ) {
			return fail(CodeInvalid, "%s num does not match capture type %q", context, typ)
		}
		numberType := typ
		if numberType == "" {
			numberType = "int"
		}
		return validateNumberForType(*literal.Num, numberType)
	}
	if typ != "" && typ != "json" && typ != "json_any" && typ != "certificate" && typ != "wallet_protocol" {
		return fail(CodeInvalid, "%s json does not match capture type %q", context, typ)
	}
	if len(literal.JSON) > maxCaptureJSON {
		return fail(CodeCapExceeded, "json literal cap is %d bytes", maxCaptureJSON)
	}
	if _, err := scanJSONFragment(literal.JSON, maxCaptureJSONDepth); err != nil {
		return err
	}
	if typ == "json" {
		trimmed := bytes.TrimSpace(literal.JSON)
		if len(trimmed) == 0 || (trimmed[0] != '{' && trimmed[0] != '[') {
			return fail(CodeInvalid, "%s json must be an object or array", context)
		}
	}
	var value any
	if err := json.Unmarshal(literal.JSON, &value); err != nil {
		return fail(CodeInvalid, "%s has invalid json", context)
	}
	return nil
}
