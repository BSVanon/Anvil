package declared

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/bsv-blockchain/go-sdk/chainhash"
)

const (
	// MaxValueKeyBytes is the immutable maximum length of one canonical value key K.
	MaxValueKeyBytes      = 65536
	maxMultiIndexElements = 64
	maxIndexEntries       = 256
)

// IndexEntry is one secondary-index write. Index is the declaration name and
// Key is the canonical value key K.
type IndexEntry struct {
	Index string
	Key   []byte
}

// ValueKey returns the canonical lookup value key for a converted value.
// normalize is applied to defined strings before tagging.
func ValueKey(value ConvertedValue, mode, normalize string) ([]byte, error) {
	if normalize == "" {
		normalize = "none"
	}
	if !validNormalize(normalize) {
		return nil, fail(CodeInvalid, "index normalization is invalid")
	}
	switch mode {
	case "exact":
	case "lower":
		if normalize != "ascii_lower" && normalize != "unicode_lower" {
			return nil, fail(CodeInvalid, "lower index must name ascii_lower or unicode_lower")
		}
	case "multi":
		if normalize != "none" {
			return nil, fail(CodeInvalid, "multi index cannot normalize values")
		}
	default:
		return nil, fail(CodeInvalid, "index mode is invalid")
	}

	switch value.Type {
	case "bytes", "pubkey":
		if normalize != "none" {
			return nil, fail(CodeInvalid, "capture type is not textual")
		}
		if valueKeyPayloadExceeds(len(value.Bytes), 2) {
			return nil, valueKeyCapError()
		}
		key := make([]byte, 2+hex.EncodedLen(len(value.Bytes)))
		copy(key, "b:")
		hex.Encode(key[2:], value.Bytes)
		return key, nil
	case "utf8", "hex", "https_url", "p2pkh_address", "uint_text":
		if valueKeyPayloadExceeds(len(value.Text), 1) {
			return nil, valueKeyCapError()
		}
		text := normalizeText(value.Text, normalize)
		if valueKeyPayloadExceeds(len(text), 1) {
			return nil, valueKeyCapError()
		}
		return stringValueKey("s:", text), nil
	case "uint_le", "varint", "uint_string":
		if normalize != "none" || value.Uint == nil {
			return nil, fail(CodeInvalid, "invalid converted unsigned value")
		}
		return []byte("n:" + strconv.FormatUint(*value.Uint, 10)), nil
	case "int":
		if normalize != "none" || value.Int == nil {
			return nil, fail(CodeInvalid, "invalid converted int value")
		}
		return []byte("n:" + strconv.FormatInt(*value.Int, 10)), nil
	case "json", "json_any", "typed_record", "wallet_protocol", "certificate":
		if normalize != "none" {
			return nil, fail(CodeInvalid, "invalid converted JSON value")
		}
		if valueKeyPayloadExceeds(len(value.JSON), 1) {
			return nil, valueKeyCapError()
		}
		if !json.Valid(value.JSON) {
			return nil, fail(CodeInvalid, "invalid converted JSON value")
		}
		return bytesValueKey("j:", value.JSON), nil
	case "json_number":
		integer, err := strconv.ParseInt(value.Text, 10, 64)
		if mode != "multi" || normalize != "none" || !validJSONNumberLiteral(value.Text) || !validIntegerSyntax(value.Text) || err != nil {
			return nil, fail(CodeInvalid, "invalid multi number")
		}
		return []byte("n:" + strconv.FormatInt(integer, 10)), nil
	case "bool":
		if mode != "multi" || normalize != "none" || value.Bool == nil {
			return nil, fail(CodeInvalid, "invalid multi bool")
		}
		return []byte("t:" + strconv.FormatBool(*value.Bool)), nil
	case "null":
		if mode != "multi" || normalize != "none" || !value.Null {
			return nil, fail(CodeInvalid, "invalid multi null")
		}
		return []byte("z:null"), nil
	default:
		return nil, fail(CodeInvalid, "capture type has no value-key encoding")
	}
}

func valueKeyPayloadExceeds(length, expansion int) bool {
	return length > (MaxValueKeyBytes-2)/expansion
}

func valueKeyCapError() error {
	return fail(CodeCapExceeded, "value key cap is 65536 bytes")
}

func stringValueKey(tag, payload string) []byte {
	key := make([]byte, len(tag)+len(payload))
	copy(key, tag)
	copy(key[len(tag):], payload)
	return key
}

func bytesValueKey(tag string, payload []byte) []byte {
	key := make([]byte, len(tag)+len(payload))
	copy(key, tag)
	copy(key[len(tag):], payload)
	return key
}

// convertJSONScalar converts one multi-index or selector JSON scalar for
// ValueKey. Objects and arrays are refused.
func convertJSONScalar(raw json.RawMessage) (ConvertedValue, error) {
	if len(raw) > maxCaptureJSON {
		return ConvertedValue{}, fail(CodeCapExceeded, "capture JSON cap is 16384 bytes")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var scalar any
	if err := dec.Decode(&scalar); err != nil || expectEOF(dec) != nil {
		return ConvertedValue{}, conversionFailure("json scalar")
	}
	switch value := scalar.(type) {
	case nil:
		return ConvertedValue{Type: "null", Null: true}, nil
	case bool:
		return ConvertedValue{Type: "bool", Bool: &value}, nil
	case string:
		return ConvertCaptureValue(Capture{Type: "utf8"}, MemberMatchExact, []byte(value))
	case json.Number:
		return ConvertCaptureValue(Capture{Type: "int"}, MemberMatchExact, []byte(value.String()))
	default:
		return ConvertedValue{}, conversionFailure("json scalar")
	}
}

// IndexEntries returns entries in declaration index order and, for multi
// indexes, JSON array order.
func IndexEntries(declaration Declaration, captures Captures) ([]IndexEntry, error) {
	entries := make([]IndexEntry, 0, len(declaration.Lookup.Indexes))
	for i, index := range declaration.Lookup.Indexes {
		capture, exists := captures.find(index.Capture)
		if !exists {
			return nil, atLocation(fail(CodeInvalid, "index references an unknown capture"), "lookup", "indexes", i, "capture")
		}
		if !capture.present {
			continue
		}
		normalize := index.Normalize
		if normalize == "" {
			normalize = capture.normalize
		}
		if normalize == "" {
			normalize = "none"
		}
		if index.Mode != "multi" {
			if len(entries) >= maxIndexEntries {
				return nil, fail(CodeCapExceeded, "index entries cap is 256")
			}
			key, err := ValueKey(capture.value, index.Mode, normalize)
			if err != nil {
				return nil, atLocation(err, "lookup", "indexes", i)
			}
			entries = append(entries, IndexEntry{Index: index.Name, Key: key})
			continue
		}
		items, err := multiScalarMessages(capture.value)
		if err != nil {
			return nil, atLocation(err, "lookup", "indexes", i)
		}
		if len(items) > maxMultiIndexElements {
			return nil, fail(CodeCapExceeded, "multi index elements cap is 64")
		}
		for element, raw := range items {
			if len(entries) >= maxIndexEntries {
				return nil, fail(CodeCapExceeded, "index entries cap is 256")
			}
			item, err := convertJSONScalar(raw)
			if err != nil {
				return nil, atLocation(err, "lookup", "indexes", i, element)
			}
			key, err := ValueKey(item, "multi", normalize)
			if err != nil {
				return nil, atLocation(err, "lookup", "indexes", i)
			}
			entries = append(entries, IndexEntry{Index: index.Name, Key: key})
		}
	}
	return entries, nil
}

func multiScalarMessages(value ConvertedValue) ([]json.RawMessage, error) {
	if value.Type != "json" && value.Type != "json_any" {
		return nil, fail(CodeInvalid, "multi index requires a JSON capture")
	}
	trimmed := bytes.TrimSpace(value.JSON)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, fail(CodeInvalid, "multi index requires a JSON array")
	}
	var raw []json.RawMessage
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return nil, conversionFailure("multi index")
	}
	return raw, nil
}

// PrimaryKey returns <lowercase txid display hex>:<vout shortest decimal>.
func PrimaryKey(txid chainhash.Hash, vout uint32) []byte {
	return []byte(strings.ToLower(txid.String()) + ":" + strconv.FormatUint(uint64(vout), 10))
}
