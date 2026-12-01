package declared

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"strconv"
)

func validateTypedLiteral(ctx validationContext, literal TypedLiteral, typ, context string) error {
	forms := count(literal.Hex != nil, literal.Str != nil, literal.Num != nil, len(literal.JSON) != 0)
	if forms != 1 {
		return ctx.fail(CodeInvalid, "%s must select exactly one of hex, str, num, or json", context)
	}
	if literal.Hex != nil {
		if typ != "" && !typedLiteralHexType(typ) {
			return ctx.at("hex").fail(CodeInvalid, "%s hex does not match capture type %q", context, typ)
		}
		if _, err := decodeLowerHex(*literal.Hex); err != nil {
			return ctx.at("hex").fail(CodeInvalid, "%s hex must be lowercase hex", context)
		}
		return nil
	}
	if literal.Str != nil {
		if typ != "" && !stringType(typ) && typ != "uint_string" {
			return ctx.at("str").fail(CodeInvalid, "%s str does not match capture type %q", context, typ)
		}
		return nil
	}
	if literal.Num != nil {
		if typ != "" && !numericType(typ) && typ != "uint_text" {
			return ctx.at("num").fail(CodeInvalid, "%s num does not match capture type %q", context, typ)
		}
		numberType := typ
		if numberType == "" {
			numberType = "int"
		}
		return validateNumberForType(ctx.at("num"), *literal.Num, numberType)
	}
	if typ != "" && typ != "json" && typ != "json_any" && typ != "certificate" && typ != "wallet_protocol" {
		return ctx.at("json").fail(CodeInvalid, "%s json does not match capture type %q", context, typ)
	}
	if len(literal.JSON) > maxCaptureJSON {
		return ctx.at("json").fail(CodeCapExceeded, "json literal cap is %d bytes", maxCaptureJSON)
	}
	if _, err := scanJSONFragment(literal.JSON, maxCaptureJSONDepth); err != nil {
		return ctx.at("json").wrap(err)
	}
	if typ == "json" {
		trimmed := bytes.TrimSpace(literal.JSON)
		if len(trimmed) == 0 || (trimmed[0] != '{' && trimmed[0] != '[') {
			return ctx.at("json").fail(CodeInvalid, "%s json must be an object or array", context)
		}
	}
	var value any
	if err := json.Unmarshal(literal.JSON, &value); err != nil {
		return ctx.at("json").fail(CodeInvalid, "%s has invalid json", context)
	}
	return nil
}

func typedLiteralHexType(typ string) bool {
	switch typ {
	case "bytes", "utf8", "hex", "pubkey", "uint_le", "varint", "p2pkh_address":
		return true
	default:
		return false
	}
}

func validateDefaultConversion(ctx validationContext, literal TypedLiteral, capture Capture, memberMatch MemberMatch) error {
	conversionCtx := ctx
	switch {
	case literal.Hex != nil:
		conversionCtx = ctx.at("hex")
	case literal.Str != nil:
		conversionCtx = ctx.at("str")
	case literal.Num != nil:
		conversionCtx = ctx.at("num")
	case len(literal.JSON) != 0:
		conversionCtx = ctx.at("json")
	}
	source, err := defaultSourceBytes(literal, capture.Type)
	if err != nil {
		return conversionCtx.wrap(err)
	}
	_, err = ConvertCaptureValue(capture, memberMatch, source)
	return conversionCtx.wrap(err)
}

func defaultSourceBytes(literal TypedLiteral, typ string) ([]byte, error) {
	switch {
	case literal.Hex != nil:
		return decodeLowerHex(*literal.Hex)
	case literal.Str != nil:
		return []byte(*literal.Str), nil
	case literal.Num != nil:
		text := literal.Num.String()
		if typ == "uint_le" || typ == "varint" {
			value, err := strconv.ParseUint(text, 10, 64)
			if err != nil {
				return nil, conversionFailure(typ)
			}
			if typ == "varint" {
				return encodeCompactSize(value), nil
			}
			var encoded [8]byte
			binary.LittleEndian.PutUint64(encoded[:], value)
			width := 8
			for width > 1 && encoded[width-1] == 0 {
				width--
			}
			return encoded[:width], nil
		}
		return []byte(text), nil
	case len(literal.JSON) != 0:
		return bytes.Clone(literal.JSON), nil
	default:
		return nil, conversionFailure(typ)
	}
}
