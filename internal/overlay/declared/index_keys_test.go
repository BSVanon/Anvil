package declared

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
)

func TestValueKeyVectors(t *testing.T) {
	u := uint64(42)
	i := int64(-42)
	truth := true
	tests := []struct {
		name      string
		value     ConvertedValue
		mode      string
		normalize string
		want      string
	}{
		{"bytes", ConvertedValue{Type: "bytes", Bytes: []byte{0, 0xab}}, "exact", "none", "b:00ab"},
		{"pubkey", ConvertedValue{Type: "pubkey", Bytes: []byte{2, 0xff}}, "exact", "none", "b:02ff"},
		{"utf8", ConvertedValue{Type: "utf8", Text: "Hello"}, "exact", "none", "s:Hello"},
		{"hex", ConvertedValue{Type: "hex", Text: "00ab"}, "exact", "none", "s:00ab"},
		{"https url", ConvertedValue{Type: "https_url", Text: "https://example.test/A"}, "exact", "none", "s:https://example.test/A"},
		{"address", ConvertedValue{Type: "p2pkh_address", Text: "1abc"}, "exact", "none", "s:1abc"},
		{"uint text", ConvertedValue{Type: "uint_text", Text: "007"}, "exact", "none", "s:007"},
		{"uint le shortest", ConvertedValue{Type: "uint_le", Uint: &u}, "exact", "none", "n:42"},
		{"varint shortest", ConvertedValue{Type: "varint", Uint: &u}, "exact", "none", "n:42"},
		{"uint string shortest", ConvertedValue{Type: "uint_string", Uint: &u}, "exact", "none", "n:42"},
		{"int shortest", ConvertedValue{Type: "int", Int: &i}, "exact", "none", "n:-42"},
		{"json canonical", ConvertedValue{Type: "json", JSON: json.RawMessage(`{"a":2,"b":1}`)}, "exact", "none", `j:{"a":2,"b":1}`},
		{"json any", ConvertedValue{Type: "json_any", JSON: json.RawMessage(`"x"`)}, "exact", "none", `j:"x"`},
		{"typed record", ConvertedValue{Type: "typed_record", JSON: json.RawMessage(`{"b":1,"a":2}`)}, "exact", "none", `j:{"b":1,"a":2}`},
		{"protocol", ConvertedValue{Type: "wallet_protocol", JSON: json.RawMessage(`[1,"test name"]`)}, "exact", "none", `j:[1,"test name"]`},
		{"certificate", ConvertedValue{Type: "certificate", JSON: json.RawMessage(`{}`)}, "exact", "none", `j:{}`},
		{"ascii lower exact", ConvertedValue{Type: "utf8", Text: "AKZ"}, "exact", "ascii_lower", "s:aKz"},
		{"unicode upper exact", ConvertedValue{Type: "utf8", Text: "straßeKſ"}, "exact", "unicode_upper", "s:STRAßEKS"},
		{"unicode lower", ConvertedValue{Type: "utf8", Text: "İſKABC"}, "lower", "unicode_lower", "s:iſkabc"},
		{"ascii lower", ConvertedValue{Type: "utf8", Text: "İſKABC"}, "lower", "ascii_lower", "s:İſKabc"},
		{"multi string", ConvertedValue{Type: "utf8", Text: "x"}, "multi", "none", "s:x"},
		{"multi number shortest", ConvertedValue{Type: "json_number", Text: "-0"}, "multi", "none", "n:0"},
		{"multi true", ConvertedValue{Type: "bool", Bool: &truth}, "multi", "none", "t:true"},
		{"multi null", ConvertedValue{Type: "null", Null: true}, "multi", "none", "z:null"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := ValueKey(test.value, test.mode, test.normalize)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != test.want {
				t.Fatalf("ValueKey = %q, want %q", got, test.want)
			}
		})
	}
}

func TestValueKeyRejectsIncompatibleModes(t *testing.T) {
	tests := []struct {
		name      string
		value     ConvertedValue
		mode      string
		normalize string
	}{
		{"unknown mode", ConvertedValue{Type: "utf8", Text: "x"}, "prefix", "none"},
		{"lower without lower normalization", ConvertedValue{Type: "utf8", Text: "x"}, "lower", "none"},
		{"multi normalization", ConvertedValue{Type: "utf8", Text: "x"}, "multi", "unicode_lower"},
		{"bytes normalization", ConvertedValue{Type: "bytes", Bytes: []byte{1}}, "exact", "ascii_lower"},
		{"bool exact", ConvertedValue{Type: "bool", Bool: boolPointer(true)}, "exact", "none"},
		{"noninteger multi number", ConvertedValue{Type: "json_number", Text: "1e3"}, "multi", "none"},
		{"plus multi number", ConvertedValue{Type: "json_number", Text: "+1"}, "multi", "none"},
		{"leading-zero multi number", ConvertedValue{Type: "json_number", Text: "01"}, "multi", "none"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := ValueKey(test.value, test.mode, test.normalize); err == nil {
				t.Fatal("ValueKey succeeded")
			}
		})
	}
}

func TestValueKeySizeFence(t *testing.T) {
	jsonAtCap := json.RawMessage(`"` + strings.Repeat("x", MaxValueKeyBytes-4) + `"`)
	tests := []struct {
		name string
		at   ConvertedValue
		over ConvertedValue
	}{
		{"bytes", ConvertedValue{Type: "bytes", Bytes: make([]byte, (MaxValueKeyBytes-2)/2)}, ConvertedValue{Type: "bytes", Bytes: make([]byte, (MaxValueKeyBytes-2)/2+1)}},
		{"text", ConvertedValue{Type: "utf8", Text: strings.Repeat("x", MaxValueKeyBytes-2)}, ConvertedValue{Type: "utf8", Text: strings.Repeat("x", MaxValueKeyBytes-1)}},
		{"JSON", ConvertedValue{Type: "json_any", JSON: jsonAtCap}, ConvertedValue{Type: "json_any", JSON: append(bytes.Clone(jsonAtCap), ' ')}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			key, err := ValueKey(test.at, "exact", "none")
			if err != nil || len(key) != MaxValueKeyBytes {
				t.Fatalf("at cap: len=%d error=%v", len(key), err)
			}
			_, err = ValueKey(test.over, "exact", "none")
			assertCapError(t, err, "65536")
		})
	}
}

func TestValueKeyRechecksAfterNormalizationGrowth(t *testing.T) {
	value := ConvertedValue{Type: "utf8", Text: strings.Repeat("Ⱥ", (MaxValueKeyBytes-2)/2)}
	_, err := ValueKey(value, "lower", "unicode_lower")
	assertCapError(t, err, "65536")
}

func TestIndexEntriesAndSelectorValueKeyApplySizeCap(t *testing.T) {
	source := make([]byte, (MaxValueKeyBytes-2)/2+1)
	rule := Rule{Captures: CaptureSet{{Name: "value", Capture: Capture{Type: "bytes"}}}}
	captures, err := BuildCaptures(rule, []CaptureInput{{Present: true, Raw: source}})
	if err != nil {
		t.Fatal(err)
	}
	declaration := Declaration{Lookup: Lookup{Indexes: []Index{{Name: "value", Capture: "value", Mode: "exact", Normalize: "none"}}}}
	_, err = IndexEntries(declaration, captures)
	assertCapError(t, err, "65536")

	_, err = selectorValueKey(ConvertedValue{Type: "utf8", Text: strings.Repeat("x", MaxValueKeyBytes-1)}, "exact", "none")
	typed, ok := err.(*Error)
	if !ok || typed.Code != CodeInvalid {
		t.Fatalf("selector error=%#v, want invalid query-layer refusal", err)
	}
}

func TestIndexEntriesMultiElementFence(t *testing.T) {
	for _, test := range []struct {
		count   int
		wantErr bool
	}{
		{count: 64},
		{count: 65, wantErr: true},
	} {
		t.Run(fmt.Sprintf("%d", test.count), func(t *testing.T) {
			declaration, captures := multiFixture(t, test.count, 1, false)
			entries, err := IndexEntries(declaration, captures)
			if test.wantErr {
				assertCapError(t, err, "64")
				return
			}
			if err != nil || len(entries) != 64 {
				t.Fatalf("entries=%d error=%v", len(entries), err)
			}
		})
	}
}

func TestIndexEntriesTotalFence(t *testing.T) {
	declaration, captures := multiFixture(t, 64, 4, false)
	entries, err := IndexEntries(declaration, captures)
	if err != nil || len(entries) != 256 {
		t.Fatalf("256 entries: len=%d error=%v", len(entries), err)
	}
	declaration, captures = multiFixture(t, 64, 4, true)
	captures.entries[1].value = ConvertedValue{Type: "caller supplied invalid type"}
	_, err = IndexEntries(declaration, captures)
	assertCapError(t, err, "256")
}

func TestMultiElementCapPrecedesElementConversion(t *testing.T) {
	raw := []byte("[" + strings.Repeat("0,", 64) + "{}]")
	rule := Rule{Captures: CaptureSet{{Name: "values", Capture: Capture{Type: "json_any"}}}}
	captures, err := BuildCaptures(rule, []CaptureInput{{Present: true, Raw: raw}})
	if err != nil {
		t.Fatal(err)
	}
	declaration := Declaration{Lookup: Lookup{Indexes: []Index{{Name: "values", Capture: "values", Mode: "multi", Normalize: "none"}}}}
	_, err = IndexEntries(declaration, captures)
	assertCapError(t, err, "64")
	_, err = SelectorKeys(rule.Captures[0].Capture, MemberMatchExact, raw, "multi", "none", "present", "none")
	assertCapError(t, err, "64")
}

func TestIndexEntriesRefusalsAndAbsence(t *testing.T) {
	tests := []struct {
		name   string
		raw    string
		absent bool
	}{
		{"non array", `"x"`, false},
		{"object element", `[{}]`, false},
		{"absent", `[]`, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			capture := Capture{Type: "json_any", Optional: test.absent}
			rule := Rule{Captures: CaptureSet{{Name: "values", Capture: capture}}}
			captures, err := BuildCaptures(rule, []CaptureInput{{Present: !test.absent, Raw: []byte(test.raw)}})
			if err != nil {
				t.Fatal(err)
			}
			declaration := Declaration{Lookup: Lookup{Indexes: []Index{{Name: "by_value", Capture: "values", Mode: "multi", Normalize: "none"}}}}
			entries, err := IndexEntries(declaration, captures)
			if test.absent {
				if err != nil || len(entries) != 0 {
					t.Fatalf("absent entries=%v error=%v", entries, err)
				}
			} else if typed, ok := err.(*Error); !ok || typed.Code != CodeInvalid {
				t.Fatalf("error=%#v, want *Error invalid", err)
			}
		})
	}
}

func TestIndexEntriesOrderAndPrimaryKey(t *testing.T) {
	rule := Rule{Captures: CaptureSet{
		{Name: "one", Capture: Capture{Type: "utf8"}},
		{Name: "many", Capture: Capture{Type: "json_any"}},
	}}
	captures, err := BuildCaptures(rule, []CaptureInput{
		{Present: true, Raw: []byte("A")},
		{Present: true, Raw: []byte(`["b","a"]`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	declaration := Declaration{Lookup: Lookup{Indexes: []Index{
		{Name: "first", Capture: "many", Mode: "multi", Normalize: "none"},
		{Name: "second", Capture: "one", Mode: "exact", Normalize: "ascii_lower"},
	}}}
	entries, err := IndexEntries(declaration, captures)
	if err != nil {
		t.Fatal(err)
	}
	want := []IndexEntry{{"first", []byte("s:b")}, {"first", []byte("s:a")}, {"second", []byte("s:a")}}
	if len(entries) != len(want) {
		t.Fatalf("entries=%v", entries)
	}
	for i := range want {
		if entries[i].Index != want[i].Index || !bytes.Equal(entries[i].Key, want[i].Key) {
			t.Fatalf("entry[%d]=%+v, want %+v", i, entries[i], want[i])
		}
	}
	hash, err := chainhash.NewHashFromHex(strings.Repeat("AB", 32))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(PrimaryKey(*hash, 10)), strings.Repeat("ab", 32)+":10"; got != want {
		t.Fatalf("PrimaryKey=%q, want %q", got, want)
	}
}

func multiFixture(t *testing.T, elements, indexes int, extra bool) (Declaration, Captures) {
	t.Helper()
	parts := make([]string, elements)
	for i := range parts {
		parts[i] = fmt.Sprintf("%d", i)
	}
	rule := Rule{Captures: CaptureSet{{Name: "values", Capture: Capture{Type: "json_any"}}}}
	sources := []CaptureInput{{Present: true, Raw: []byte("[" + strings.Join(parts, ",") + "]")}}
	if extra {
		rule.Captures = append(rule.Captures, NamedCapture{Name: "extra", Capture: Capture{Type: "utf8"}})
		sources = append(sources, CaptureInput{Present: true, Raw: []byte("x")})
	}
	captures, err := BuildCaptures(rule, sources)
	if err != nil {
		t.Fatal(err)
	}
	declaration := Declaration{}
	for i := 0; i < indexes; i++ {
		declaration.Lookup.Indexes = append(declaration.Lookup.Indexes, Index{Name: fmt.Sprintf("multi_%d", i), Capture: "values", Mode: "multi", Normalize: "none"})
	}
	if extra {
		declaration.Lookup.Indexes = append(declaration.Lookup.Indexes, Index{Name: "extra", Capture: "extra", Mode: "exact", Normalize: "none"})
	}
	return declaration, captures
}

func assertCapError(t *testing.T, err error, bound string) {
	t.Helper()
	typed, ok := err.(*Error)
	if !ok || typed.Code != CodeCapExceeded || !strings.Contains(typed.Message, bound) {
		t.Fatalf("error=%#v, want cap_exceeded naming %s", err, bound)
	}
}
