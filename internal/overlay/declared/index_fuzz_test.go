package declared

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func FuzzValueKey(f *testing.F) {
	f.Add([]byte(`["A",1,true,null]`), uint8(0))
	f.Add([]byte(`[{"hostile":[]}]`), uint8(7))
	f.Add([]byte("İſK"), uint8(13))
	f.Fuzz(func(t *testing.T, data []byte, selector uint8) {
		value := fuzzConvertedValue(data, selector)
		modes := [...]string{"exact", "lower", "multi", "invalid"}
		normalizations := [...]string{"none", "ascii_lower", "unicode_lower", "unicode_upper", "invalid"}
		mode := modes[int(selector)%len(modes)]
		normalize := normalizations[int(selector)%len(normalizations)]
		if selector&0x40 != 0 {
			mode = string(data)
		}
		if selector&0x80 != 0 {
			normalize = string(data)
		}
		_, err := ValueKey(value, mode, normalize)
		assertFixedError(t, err, data)

		rule := Rule{Captures: CaptureSet{{Name: "value", Capture: Capture{Type: "json_any"}}}}
		captures, buildErr := BuildCaptures(rule, []CaptureInput{{Present: true, Raw: data}})
		assertFixedError(t, buildErr, data)
		if buildErr != nil {
			return
		}
		declaration := Declaration{Lookup: Lookup{Indexes: []Index{{Name: "value", Capture: "value", Mode: "multi", Normalize: "none"}}}}
		_, indexErr := IndexEntries(declaration, captures)
		assertFixedError(t, indexErr, data)
	})
}

func fuzzConvertedValue(data []byte, selector uint8) ConvertedValue {
	switch selector % 9 {
	case 0:
		return ConvertedValue{Type: "bytes", Bytes: data}
	case 1:
		return ConvertedValue{Type: "utf8", Text: string(data)}
	case 2:
		var padded [8]byte
		copy(padded[:], data)
		value := binary.LittleEndian.Uint64(padded[:])
		return ConvertedValue{Type: "uint_le", Uint: &value}
	case 3:
		var padded [8]byte
		copy(padded[:], data)
		value := int64(binary.LittleEndian.Uint64(padded[:]))
		return ConvertedValue{Type: "int", Int: &value}
	case 4:
		return ConvertedValue{Type: "json_any", JSON: json.RawMessage(data)}
	case 5:
		return ConvertedValue{Type: "json_number", Text: string(data)}
	case 6:
		value := len(data)%2 == 0
		return ConvertedValue{Type: "bool", Bool: &value}
	case 7:
		return ConvertedValue{Type: "null", Null: true}
	default:
		return ConvertedValue{Type: string(data)}
	}
}

func assertFixedError(t *testing.T, err error, fuzzBytes ...[]byte) {
	t.Helper()
	if err == nil {
		return
	}
	typed, ok := err.(*Error)
	if !ok {
		t.Fatalf("non-fixed error %T: %v", err, err)
	}
	if _, fixed := fixedKeyLayerMessages[typed.Message]; fixed {
		return
	}
	for _, hostile := range fuzzBytes {
		if len(hostile) > 0 && strings.Contains(typed.Message, string(hostile)) {
			t.Fatalf("error message %q contains fuzz bytes %q", typed.Message, hostile)
		}
	}
	if len(fuzzBytes) == 0 {
		t.Fatalf("error message %q is not in the fixed set", typed.Message)
	}
}

var fixedKeyLayerMessages = map[string]struct{}{
	"index normalization is invalid":                                      {},
	"lower index must name ascii_lower or unicode_lower":                  {},
	"multi index cannot normalize values":                                 {},
	"index mode is invalid":                                               {},
	"capture type is not textual":                                         {},
	"invalid converted unsigned value":                                    {},
	"invalid converted int value":                                         {},
	"invalid converted JSON value":                                        {},
	"invalid multi number":                                                {},
	"invalid multi bool":                                                  {},
	"invalid multi null":                                                  {},
	"capture type has no value-key encoding":                              {},
	"value does not convert to capture type":                              {},
	"multi index requires a JSON capture":                                 {},
	"multi index requires a JSON array":                                   {},
	"member-match mode is invalid":                                        {},
	"selector trim is invalid":                                            {},
	"selector trim requires a textual capture":                            {},
	"selector presence is invalid":                                        {},
	"selector normalization is invalid":                                   {},
	"selector value key exceeds its cap":                                  {},
	fmt.Sprintf("value key cap is %d bytes", MaxValueKeyBytes):            {},
	fmt.Sprintf("capture JSON cap is %d bytes", maxCaptureJSON):           {},
	fmt.Sprintf("selector value cap is %d bytes", maxCaptureJSON):         {},
	fmt.Sprintf("multi index elements cap is %d", maxMultiIndexElements):  {},
	fmt.Sprintf("multi selector values cap is %d", maxMultiIndexElements): {},
	fmt.Sprintf("index entries cap is %d", maxIndexEntries):               {},
}
