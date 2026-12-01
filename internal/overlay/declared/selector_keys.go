package declared

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"

	base58 "github.com/bsv-blockchain/go-sdk/compat/base58"
	crypto "github.com/bsv-blockchain/go-sdk/primitives/hash"
)

// SelectorKeys converts one already-resolved, non-null query member into its
// probe keys. T2 passes the capture, declaration member-match mode, target
// index mode, and the selector's trim, presence, and normalization settings.
// A nonempty string made absent by trimming returns no keys; multi returns one
// key per scalar array element in array order.
//
// Query-object member matching and null/reset handling happen before this
// call. Selector combination, query-wide value caps, and equal-fold scans stay
// with T2.
func SelectorKeys(capture Capture, memberMatch MemberMatch, raw json.RawMessage, mode, trim, presence, normalize string) ([][]byte, error) {
	if memberMatch == "" {
		memberMatch = MemberMatchExact
	}
	if trim == "" {
		trim = "none"
	}
	if presence == "" {
		presence = "present"
	}
	if normalize == "" {
		normalize = "none"
	}
	if memberMatch != MemberMatchExact && memberMatch != MemberMatchCaseFold {
		return nil, fail(CodeInvalid, "member-match mode is invalid")
	}
	if trim != "none" && trim != "unicode_space" {
		return nil, fail(CodeInvalid, "selector trim is invalid")
	}
	if trim != "none" && !stringType(capture.Type) {
		return nil, fail(CodeInvalid, "selector trim requires a textual capture")
	}
	if presence != "present" && presence != "nonempty" {
		return nil, fail(CodeInvalid, "selector presence is invalid")
	}
	if !validNormalize(normalize) {
		return nil, fail(CodeInvalid, "selector normalization is invalid")
	}
	if len(raw) > maxCaptureJSON {
		return nil, fail(CodeCapExceeded, "selector value cap is 16384 bytes")
	}

	if mode == "multi" {
		unconverted, err := multiSelectorMessages(raw)
		if err != nil {
			return nil, err
		}
		if len(unconverted) > maxMultiIndexElements {
			return nil, fail(CodeCapExceeded, "multi selector values cap is 64")
		}
		converted, err := convertCaptureValue(capture, memberMatch, raw, selectorConversion)
		if err != nil {
			return nil, err
		}
		items, err := multiScalarMessages(converted)
		if err != nil {
			return nil, err
		}
		keys := make([][]byte, len(items))
		for i, item := range items {
			convertedItem, convertErr := convertJSONScalar(item)
			if convertErr != nil {
				return nil, atLocation(convertErr, i)
			}
			keys[i], err = selectorValueKey(convertedItem, mode, normalize)
			if err != nil {
				return nil, atLocation(err, i)
			}
		}
		return keys, nil
	}

	source, present, err := selectorSource(capture, raw, trim, presence)
	if err != nil || !present {
		return nil, err
	}
	converted, err := convertCaptureValue(capture, memberMatch, source, selectorConversion)
	if err != nil {
		return nil, err
	}
	key, err := selectorValueKey(converted, mode, normalize)
	if err != nil {
		return nil, err
	}
	return [][]byte{key}, nil
}

func multiSelectorMessages(raw json.RawMessage) ([]json.RawMessage, error) {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, conversionFailure("multi selector")
	}
	return items, nil
}

func selectorValueKey(value ConvertedValue, mode, normalize string) ([]byte, error) {
	key, err := ValueKey(value, mode, normalize)
	if typed, ok := err.(*Error); ok && typed.Code == CodeCapExceeded {
		return nil, fail(CodeInvalid, "selector value key exceeds its cap")
	}
	return key, err
}

func selectorSource(capture Capture, raw json.RawMessage, trim, presence string) ([]byte, bool, error) {
	switch capture.Type {
	case "bytes", "utf8", "hex", "pubkey", "uint_text", "https_url", "p2pkh_address":
		value, err := selectorString(raw)
		if err != nil {
			return nil, false, err
		}
		if trim == "unicode_space" {
			value = strings.TrimSpace(value)
		}
		if presence == "nonempty" && value == "" {
			return nil, false, nil
		}
		switch capture.Type {
		case "bytes", "hex", "pubkey":
			source, err := decodeLowerHex(value)
			if err != nil {
				return nil, false, conversionFailure(capture.Type)
			}
			return source, true, nil
		case "p2pkh_address":
			source, err := selectorAddressSource(value)
			return source, true, err
		default:
			return []byte(value), true, nil
		}
	case "uint_le", "varint", "uint_string", "int":
		value, err := selectorInteger(raw)
		if err != nil {
			return nil, false, err
		}
		number := json.Number(strconv.FormatInt(value, 10))
		source, err := defaultSourceBytes(TypedLiteral{Num: &number}, capture.Type)
		return source, true, err
	default:
		return bytes.Clone(raw), true, nil
	}
}

func selectorString(raw json.RawMessage) (string, error) {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", conversionFailure("selector string")
	}
	return value, nil
}

func selectorInteger(raw json.RawMessage) (int64, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var decoded any
	if err := dec.Decode(&decoded); err != nil || expectEOF(dec) != nil {
		return 0, conversionFailure("selector integer")
	}
	number, ok := decoded.(json.Number)
	if !ok || !validIntegerSyntax(number.String()) {
		return 0, conversionFailure("selector integer")
	}
	value, err := strconv.ParseInt(number.String(), 10, 64)
	if err != nil {
		return 0, conversionFailure("selector integer")
	}
	return value, nil
}

func selectorAddressSource(value string) ([]byte, error) {
	decoded, err := base58.Decode(value)
	if err != nil || len(decoded) != 25 || decoded[0] != 0 {
		return nil, conversionFailure("p2pkh_address")
	}
	checksum := crypto.Sha256d(decoded[:21])
	if !bytes.Equal(checksum[:4], decoded[21:]) {
		return nil, conversionFailure("p2pkh_address")
	}
	return bytes.Clone(decoded[1:21]), nil
}
