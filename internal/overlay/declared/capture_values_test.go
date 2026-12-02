package declared

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"testing"
)

func TestBuildCapturesConversionFailureEveryType(t *testing.T) {
	publicKey, err := hex.DecodeString("0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798")
	if err != nil {
		t.Fatal(err)
	}
	certificate := validCertificateJSON(t, publicKey)
	tests := []struct {
		name    string
		capture Capture
		valid   []byte
		invalid []byte
	}{
		{"bytes", Capture{Type: "bytes", Len: uint64Pointer(1)}, []byte{1}, nil},
		{"utf8", Capture{Type: "utf8"}, []byte("ok"), []byte{0xff}},
		{"hex", Capture{Type: "hex", Len: uint64Pointer(1)}, []byte{1}, []byte{1, 2}},
		{"pubkey", Capture{Type: "pubkey"}, publicKey, bytes.Repeat([]byte{1}, 33)},
		{"uint_le", Capture{Type: "uint_le"}, []byte{1}, bytes.Repeat([]byte{1}, 9)},
		{"varint", Capture{Type: "varint"}, []byte{1}, []byte{0xfd, 1}},
		{"uint_string", Capture{Type: "uint_string", LeadingZeros: "allow"}, []byte("7"), []byte("x")},
		{"uint_text", Capture{Type: "uint_text", LeadingZeros: "refuse"}, []byte("7"), []byte("07")},
		{"int", Capture{Type: "int"}, []byte("-7"), []byte("1.2")},
		{"json", Capture{Type: "json"}, []byte(`{"a":1}`), []byte(`"x"`)},
		{"json_any", Capture{Type: "json_any"}, []byte(`true`), []byte(`{`)},
		{"typed_record", Capture{Type: "typed_record", Fields: []TypedRecordField{{Name: "v", Type: "string"}}}, []byte(`{"v":"x"}`), []byte(`{"v":1}`)},
		{"https_url", Capture{Type: "https_url"}, []byte("https://example.test"), []byte("http://example.test")},
		{"p2pkh_address", Capture{Type: "p2pkh_address"}, make([]byte, 20), make([]byte, 19)},
		{"wallet_protocol", Capture{Type: "wallet_protocol"}, []byte(`[1,"test name"]`), []byte(`[3,"test name"]`)},
		{"certificate", Capture{Type: "certificate"}, certificate, []byte(`{}`)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rule := Rule{Captures: CaptureSet{{Name: "value", Capture: test.capture}}}
			if _, err := BuildCaptures(rule, []CaptureInput{{Present: true, Raw: test.valid}}); err != nil {
				t.Fatalf("valid source: %v", err)
			}
			_, err := BuildCaptures(rule, []CaptureInput{{Present: true, Raw: test.invalid}})
			if typed, ok := err.(*Error); !ok || typed.Code != CodeInvalid {
				t.Fatalf("invalid source error = %#v, want *Error invalid", err)
			}
		})
	}
}

func TestBuildCapturesDefaultsEveryType(t *testing.T) {
	publicKeyHex := "0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798"
	publicKey, err := hex.DecodeString(publicKeyHex)
	if err != nil {
		t.Fatal(err)
	}
	certificate := validCertificateJSON(t, publicKey)
	one := json.Number("1")
	minusOne := json.Number("-1")
	tests := []struct {
		name    string
		capture Capture
		literal TypedLiteral
	}{
		{"bytes", Capture{Type: "bytes"}, TypedLiteral{Hex: stringPointer("01")}},
		{"utf8", Capture{Type: "utf8"}, TypedLiteral{Str: stringPointer("text")}},
		{"hex", Capture{Type: "hex"}, TypedLiteral{Hex: stringPointer("ab")}},
		{"pubkey", Capture{Type: "pubkey"}, TypedLiteral{Hex: &publicKeyHex}},
		{"uint_le", Capture{Type: "uint_le"}, TypedLiteral{Num: &one}},
		{"varint", Capture{Type: "varint"}, TypedLiteral{Num: &one}},
		{"uint_string", Capture{Type: "uint_string", LeadingZeros: "allow"}, TypedLiteral{Num: &one}},
		{"uint_text", Capture{Type: "uint_text", LeadingZeros: "allow"}, TypedLiteral{Num: &one}},
		{"int", Capture{Type: "int"}, TypedLiteral{Num: &minusOne}},
		{"json", Capture{Type: "json"}, TypedLiteral{JSON: json.RawMessage(`{"a":1}`)}},
		{"json_any", Capture{Type: "json_any"}, TypedLiteral{JSON: json.RawMessage(`true`)}},
		{"typed_record", Capture{Type: "typed_record", Fields: []TypedRecordField{{Name: "v", Type: "string"}}}, TypedLiteral{JSON: json.RawMessage(`{"v":"x"}`)}},
		{"https_url", Capture{Type: "https_url"}, TypedLiteral{Str: stringPointer("https://example.test")}},
		{"p2pkh_address", Capture{Type: "p2pkh_address"}, TypedLiteral{Hex: stringPointer("0000000000000000000000000000000000000000")}},
		{"wallet_protocol", Capture{Type: "wallet_protocol"}, TypedLiteral{JSON: json.RawMessage(`[1,"test name"]`)}},
		{"certificate", Capture{Type: "certificate"}, TypedLiteral{JSON: certificate}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			test.capture.Optional = true
			test.capture.Default = &test.literal
			rule := Rule{Captures: CaptureSet{{Name: "value", Capture: test.capture}}}
			captures, err := BuildCaptures(rule, []CaptureInput{{Present: false}})
			if err != nil {
				t.Fatal(err)
			}
			if _, present := captures.Get("value"); !present {
				t.Fatal("defaulted capture is absent")
			}
		})
	}
}

func TestCapturesAbsenceOrderAndImmutability(t *testing.T) {
	rule := Rule{Captures: CaptureSet{
		{Name: "first", Capture: Capture{Type: "bytes"}},
		{Name: "missing", Capture: Capture{Type: "utf8", Optional: true}},
		{Name: "last", Capture: Capture{Type: "json_any"}},
	}}
	captures, err := BuildCaptures(rule, []CaptureInput{
		{Present: true, Raw: []byte{1}},
		{Present: false, Raw: []byte("ignored")},
		{Present: true, Raw: []byte(`{"a":1}`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	var presence []bool
	for captured := range captures.All() {
		names = append(names, captured.Name)
		presence = append(presence, captured.Present)
	}
	if got, want := names, []string{"first", "missing", "last"}; !equalStrings(got, want) {
		t.Fatalf("names = %v, want %v", got, want)
	}
	if presence[0] != true || presence[1] != false || presence[2] != true {
		t.Fatalf("presence = %v", presence)
	}
	first, _ := captures.Get("first")
	first.Bytes[0] = 9
	again, _ := captures.Get("first")
	if again.Bytes[0] != 1 {
		t.Fatal("mutating returned bytes changed Captures")
	}
	last, _ := captures.Get("last")
	last.JSON[0] = '['
	again, _ = captures.Get("last")
	if string(again.JSON) != `{"a":1}` {
		t.Fatal("mutating returned JSON changed Captures")
	}
}

func TestPreparedCaptureInputBuildsTheSameImmutableSnapshot(t *testing.T) {
	rule := Rule{Captures: CaptureSet{{Name: "value", Capture: Capture{Type: "bytes"}}}}
	source := []byte{1, 2, 3}
	prepared, borrowed, present, err := PrepareCaptureInput(
		&rule.Captures[0].Capture,
		CaptureInput{Present: true, Raw: source},
	)
	if err != nil || !present {
		t.Fatalf("PrepareCaptureInput present = %v, err = %v", present, err)
	}
	if &borrowed.Bytes[0] != &source[0] {
		t.Fatal("prepared bytes do not borrow the read-only source")
	}
	captures, err := BuildCaptures(rule, []CaptureInput{prepared})
	if err != nil {
		t.Fatal(err)
	}
	source[0] = 9
	value, ok := captures.Get("value")
	if !ok || !bytes.Equal(value.Bytes, []byte{1, 2, 3}) {
		t.Fatalf("prepared snapshot = %v, present = %v", value.Bytes, ok)
	}
}

func equalStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}
