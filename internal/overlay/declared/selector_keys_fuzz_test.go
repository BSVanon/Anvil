package declared

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
)

func FuzzSelectorKeysRoundTrip(f *testing.F) {
	f.Add([]byte("hello"), uint8(0))
	f.Add([]byte{0, 0xab, 0xff}, uint8(1))
	f.Add([]byte{0xff, 0xff, 0xff, 0xff}, uint8(3))
	f.Fuzz(func(t *testing.T, data []byte, choice uint8) {
		if len(data) > 1024 {
			data = data[:1024]
		}
		capture, source, selector := fuzzSelectorValue(t, data, choice)
		length := uint64(len(source))
		capture.Len = &length
		rule := Rule{Captures: CaptureSet{{Name: "value", Capture: capture}}}
		captures, err := BuildCaptures(rule, []CaptureInput{{Present: true, Raw: source}})
		if err != nil {
			t.Fatalf("generated admission value failed: %v", err)
		}
		declaration := Declaration{Lookup: Lookup{Indexes: []Index{{Name: "value", Capture: "value", Mode: "exact", Normalize: "none"}}}}
		entries, err := IndexEntries(declaration, captures)
		if err != nil || len(entries) != 1 {
			t.Fatalf("IndexEntries = %v, %v", entries, err)
		}
		keys, err := SelectorKeys(capture, MemberMatchExact, selector, "exact", "none", "present", "none")
		if err != nil || len(keys) != 1 {
			t.Fatalf("SelectorKeys = %q, %v", keys, err)
		}
		if !bytes.Equal(entries[0].Key, keys[0]) {
			t.Fatalf("admission K=%q selector K=%q", entries[0].Key, keys[0])
		}
	})
}

func fuzzSelectorValue(t *testing.T, data []byte, choice uint8) (Capture, []byte, json.RawMessage) {
	t.Helper()
	switch choice % 6 {
	case 0:
		return Capture{Type: "bytes"}, data, mustJSON(t, hex.EncodeToString(data))
	case 1:
		return Capture{Type: "hex"}, data, mustJSON(t, hex.EncodeToString(data))
	case 2:
		text := strings.ToValidUTF8(string(data), "�")
		return Capture{Type: "utf8"}, []byte(text), mustJSON(t, text)
	case 3:
		var padded [8]byte
		copy(padded[:], data)
		value := int64(binary.LittleEndian.Uint64(padded[:]))
		text := strconv.FormatInt(value, 10)
		return Capture{Type: "int"}, []byte(text), json.RawMessage(text)
	case 4:
		var padded [8]byte
		copy(padded[:], data)
		value := int64(binary.LittleEndian.Uint64(padded[:]) & uint64(^uint64(0)>>1))
		text := strconv.FormatInt(value, 10)
		number := json.Number(text)
		source, err := defaultSourceBytes(TypedLiteral{Num: &number}, "uint_le")
		if err != nil {
			t.Fatal(err)
		}
		return Capture{Type: "uint_le"}, source, json.RawMessage(text)
	default:
		text := strings.ToValidUTF8(string(data), "�")
		raw := mustJSON(t, text)
		return Capture{Type: "json_any"}, raw, raw
	}
}

func mustJSON(t *testing.T, value any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
