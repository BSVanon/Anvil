package admission

import (
	"bytes"
	"encoding/json"
	"io"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
)

func selectJSONPath(source []byte, path declared.JSONPath, targetType string, optional bool, memberMatch declared.MemberMatch) ([]byte, bool, bool, bool) {
	if len(path) == 0 {
		return nil, false, true, false
	}
	return walkJSONPath(bytes.TrimSpace(source), path, targetType, optional, memberMatch)
}

func walkJSONPath(raw json.RawMessage, path declared.JSONPath, targetType string, optional bool, memberMatch declared.MemberMatch) ([]byte, bool, bool, bool) {
	if len(path) == 0 {
		return jsonLeaf(raw, targetType, optional)
	}
	step := path[0]
	if step.Key != nil {
		return walkJSONObject(raw, *step.Key, path[1:], targetType, optional, memberMatch)
	}
	if step.Index != nil {
		return walkJSONArray(raw, *step.Index, path[1:], targetType, optional, memberMatch)
	}
	return nil, false, true, false
}

func walkJSONObject(raw json.RawMessage, key string, rest declared.JSONPath, targetType string, optional bool, memberMatch declared.MemberMatch) ([]byte, bool, bool, bool) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	start, err := decoder.Token()
	if err != nil || start != json.Delim('{') {
		return nil, false, true, false
	}
	var selected []byte
	present := false
	selectedNumeric := false
	for decoder.More() {
		memberToken, err := decoder.Token()
		if err != nil {
			return nil, false, true, false
		}
		member, ok := memberToken.(string)
		if !ok {
			return nil, false, true, false
		}
		var value json.RawMessage
		if decoder.Decode(&value) != nil {
			return nil, false, true, false
		}
		if !memberMatch.Matches(member, key) {
			continue
		}
		trimmed := bytes.TrimSpace(value)
		if bytes.Equal(trimmed, []byte("null")) && len(rest) != 0 {
			selected, present, selectedNumeric = nil, false, false
			continue
		}
		if bytes.Equal(trimmed, []byte("null")) && len(rest) == 0 && nullKeepsEarlier(targetType) {
			if present || optional {
				continue
			}
			return nil, false, true, false
		}
		candidate, candidatePresent, malformed, candidateNumeric := walkJSONPath(trimmed, rest, targetType, optional, memberMatch)
		if malformed {
			return nil, false, true, false
		}
		if candidatePresent {
			selected, present, selectedNumeric = candidate, true, candidateNumeric
		} else if bytes.Equal(trimmed, []byte("null")) {
			if !nullKeepsEarlier(targetType) || !present {
				selected, present, selectedNumeric = nil, false, false
			}
		}
	}
	end, err := decoder.Token()
	if err != nil || end != json.Delim('}') || !jsonDecoderEOF(decoder) {
		return nil, false, true, false
	}
	return selected, present, false, selectedNumeric
}

func walkJSONArray(raw json.RawMessage, index int, rest declared.JSONPath, targetType string, optional bool, memberMatch declared.MemberMatch) ([]byte, bool, bool, bool) {
	var values []json.RawMessage
	if index < 0 || json.Unmarshal(raw, &values) != nil {
		return nil, false, true, false
	}
	if index >= len(values) {
		return nil, false, false, false
	}
	trimmed := bytes.TrimSpace(values[index])
	if bytes.Equal(trimmed, []byte("null")) && len(rest) != 0 {
		return nil, false, false, false
	}
	return walkJSONPath(trimmed, rest, targetType, optional, memberMatch)
}

func jsonLeaf(raw json.RawMessage, targetType string, optional bool) ([]byte, bool, bool, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, false, true, false
	}
	if bytes.Equal(trimmed, []byte("null")) {
		if optional {
			return nil, false, false, false
		}
		if targetType == "json_any" {
			return []byte("null"), true, false, false
		}
		return nil, false, true, false
	}
	if targetType == "json" || targetType == "json_any" {
		if !json.Valid(trimmed) {
			return nil, false, true, false
		}
		return bytes.Clone(trimmed), true, false, false
	}
	if trimmed[0] == '"' {
		if !jsonStringTarget(targetType) {
			return nil, false, true, false
		}
		var value string
		if json.Unmarshal(trimmed, &value) != nil {
			return nil, false, true, false
		}
		return []byte(value), true, false, false
	}
	var number json.Number
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.UseNumber()
	if decoder.Decode(&number) == nil && jsonDecoderEOF(decoder) {
		if !jsonNumericTarget(targetType) {
			return nil, false, true, false
		}
		return []byte(number.String()), true, false, true
	}
	if (trimmed[0] == '{' && targetType == "certificate") || (trimmed[0] == '[' && targetType == "wallet_protocol") {
		return bytes.Clone(trimmed), true, false, false
	}
	return nil, false, true, false
}

func jsonStringTarget(targetType string) bool {
	switch targetType {
	case "bytes", "utf8", "hex", "pubkey", "uint_le", "varint", "uint_string", "uint_text", "https_url", "p2pkh_address":
		return true
	default:
		return false
	}
}

func jsonNumericTarget(targetType string) bool {
	switch targetType {
	case "uint_le", "varint", "uint_string", "uint_text", "int":
		return true
	default:
		return false
	}
}

func jsonDecoderEOF(decoder *json.Decoder) bool {
	var extra any
	return decoder.Decode(&extra) == io.EOF
}

func nullKeepsEarlier(targetType string) bool {
	switch targetType {
	case "bytes", "utf8", "hex", "pubkey", "uint_le", "varint", "uint_string", "uint_text", "int", "https_url", "p2pkh_address":
		return true
	default:
		return false
	}
}
