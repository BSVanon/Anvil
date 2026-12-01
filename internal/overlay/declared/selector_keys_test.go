package declared

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
)

func TestSelectorKeysRoundTripEveryCaptureType(t *testing.T) {
	publicKeyHex := "0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798"
	publicKey, err := hex.DecodeString(publicKeyHex)
	if err != nil {
		t.Fatal(err)
	}
	certificate := validCertificateJSON(t, publicKey)
	addressValue, err := ConvertCaptureValue(Capture{Type: "p2pkh_address"}, MemberMatchExact, make([]byte, 20))
	if err != nil {
		t.Fatal(err)
	}
	addressJSON, err := json.Marshal(addressValue.Text)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name     string
		capture  Capture
		source   []byte
		selector json.RawMessage
	}{
		{"bytes", Capture{Type: "bytes"}, []byte{0, 0xab}, json.RawMessage(`"00ab"`)},
		{"utf8", Capture{Type: "utf8"}, []byte("Hello"), json.RawMessage(`"Hello"`)},
		{"hex", Capture{Type: "hex"}, []byte{0, 0xab}, json.RawMessage(`"00ab"`)},
		{"pubkey", Capture{Type: "pubkey"}, publicKey, json.RawMessage(`"` + publicKeyHex + `"`)},
		{"uint_le", Capture{Type: "uint_le"}, []byte{42}, json.RawMessage(`42`)},
		{"varint", Capture{Type: "varint"}, []byte{42}, json.RawMessage(`42`)},
		{"uint_string", Capture{Type: "uint_string", LeadingZeros: "allow"}, []byte("42"), json.RawMessage(`42`)},
		{"uint_text", Capture{Type: "uint_text", LeadingZeros: "allow"}, []byte("007"), json.RawMessage(`"007"`)},
		{"int", Capture{Type: "int"}, []byte("-42"), json.RawMessage(`-42`)},
		{"json", Capture{Type: "json"}, []byte(`{"b":1,"a":2}`), json.RawMessage(`{"b":1,"a":2}`)},
		{"json_any", Capture{Type: "json_any"}, []byte(`["x",1]`), json.RawMessage(`["x",1]`)},
		{"typed_record", Capture{Type: "typed_record", Fields: []TypedRecordField{{Name: "v", Type: "string"}}}, []byte(`{"v":"x"}`), json.RawMessage(`{"v":"x"}`)},
		{"https_url", Capture{Type: "https_url"}, []byte("https://example.test/a"), json.RawMessage(`"https://example.test/a"`)},
		{"p2pkh_address", Capture{Type: "p2pkh_address"}, make([]byte, 20), addressJSON},
		{"wallet_protocol", Capture{Type: "wallet_protocol"}, []byte(`[1,"test name"]`), json.RawMessage(`[1,"test name"]`)},
		{"certificate", Capture{Type: "certificate"}, certificate, certificate},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rule := Rule{Captures: CaptureSet{{Name: "value", Capture: test.capture}}}
			captures, err := BuildCaptures(rule, []CaptureInput{{Present: true, Raw: test.source}}, MemberMatchExact)
			if err != nil {
				t.Fatalf("admission conversion: %v", err)
			}
			declaration := Declaration{Lookup: Lookup{Indexes: []Index{{Name: "value", Capture: "value", Mode: "exact", Normalize: "none"}}}}
			entries, err := IndexEntries(declaration, captures)
			if err != nil || len(entries) != 1 {
				t.Fatalf("IndexEntries = %v, %v", entries, err)
			}
			keys, err := SelectorKeys(test.capture, MemberMatchExact, test.selector, "exact", "none", "present", "none")
			if err != nil || len(keys) != 1 {
				t.Fatalf("SelectorKeys = %q, %v", keys, err)
			}
			if !bytes.Equal(keys[0], entries[0].Key) {
				t.Fatalf("selector K = %q, admission K = %q", keys[0], entries[0].Key)
			}
		})
	}
}

func TestMultiIntegerAdmissionAndSelectorRules(t *testing.T) {
	tests := []struct {
		literal string
		want    string
		refuse  bool
	}{
		{"1", "n:1", false},
		{"-0", "n:0", false},
		{"9223372036854775807", "n:9223372036854775807", false},
		{"9223372036854775808", "", true},
		{"1.0", "", true},
		{"1e2", "", true},
		{"1.5", "", true},
	}
	capture := Capture{Type: "json_any"}
	declaration := Declaration{Lookup: Lookup{Indexes: []Index{{Name: "value", Capture: "value", Mode: "multi", Normalize: "none"}}}}
	for _, test := range tests {
		t.Run(test.literal, func(t *testing.T) {
			raw := json.RawMessage("[" + test.literal + "]")
			rule := Rule{Captures: CaptureSet{{Name: "value", Capture: capture}}}
			captures, err := BuildCaptures(rule, []CaptureInput{{Present: true, Raw: raw}})
			if err != nil {
				t.Fatalf("BuildCaptures: %v", err)
			}
			entries, admissionErr := IndexEntries(declaration, captures)
			keys, selectorErr := SelectorKeys(capture, MemberMatchExact, raw, "multi", "none", "present", "none")
			if test.refuse {
				assertFixedError(t, admissionErr)
				assertFixedError(t, selectorErr)
				if admissionErr == nil || selectorErr == nil {
					t.Fatalf("admission error=%v selector error=%v, want both refused", admissionErr, selectorErr)
				}
				return
			}
			if admissionErr != nil || selectorErr != nil || len(entries) != 1 || len(keys) != 1 {
				t.Fatalf("entries=%v keys=%q admission error=%v selector error=%v", entries, keys, admissionErr, selectorErr)
			}
			if string(entries[0].Key) != test.want || !bytes.Equal(entries[0].Key, keys[0]) {
				t.Fatalf("admission K=%q selector K=%q, want %q", entries[0].Key, keys[0], test.want)
			}
		})
	}
}

func TestSelectorKeysRefusesInvalidDisplayValues(t *testing.T) {
	validAddress, err := ConvertCaptureValue(Capture{Type: "p2pkh_address"}, MemberMatchExact, make([]byte, 20))
	if err != nil {
		t.Fatal(err)
	}
	badAddress := validAddress.Text[:len(validAddress.Text)-1] + "2"
	if strings.HasSuffix(validAddress.Text, "2") {
		badAddress = validAddress.Text[:len(validAddress.Text)-1] + "1"
	}
	badAddressJSON, err := json.Marshal(badAddress)
	if err != nil {
		t.Fatal(err)
	}
	tooLarge, err := json.Marshal(strings.Repeat("x", maxCaptureJSON))
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		capture Capture
		raw     json.RawMessage
	}{
		{"uppercase hex", Capture{Type: "bytes"}, json.RawMessage(`"AB"`)},
		{"odd length hex", Capture{Type: "hex"}, json.RawMessage(`"a"`)},
		{"invalid compressed pubkey", Capture{Type: "pubkey"}, json.RawMessage(`"02` + strings.Repeat("ff", 32) + `"`)},
		{"bad address checksum", Capture{Type: "p2pkh_address"}, badAddressJSON},
		{"disallowed JSON kind", Capture{Type: "json"}, json.RawMessage(`true`)},
		{"disallowed JSON size", Capture{Type: "json_any"}, tooLarge},
		{"negative unsigned", Capture{Type: "uint_le"}, json.RawMessage(`-1`)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			keys, err := SelectorKeys(test.capture, MemberMatchExact, test.raw, "exact", "none", "present", "none")
			if len(keys) != 0 || err == nil {
				t.Fatalf("SelectorKeys = %q, %v, want fixed-code refusal", keys, err)
			}
			assertFixedError(t, err)
		})
	}
}

func TestSelectorKeysTrimmedNonemptyIsAbsent(t *testing.T) {
	keys, err := SelectorKeys(Capture{Type: "utf8"}, MemberMatchExact, json.RawMessage(`" \t"`), "exact", "unicode_space", "nonempty", "none")
	if err != nil || len(keys) != 0 {
		t.Fatalf("SelectorKeys = %q, %v, want absent", keys, err)
	}
}

func TestSelectorKeysIgnoresAdmittedSourceSizeLimits(t *testing.T) {
	two := uint64(2)
	eight := uint64(8)
	urlPrefix := "https://example.test/"
	longURLSource := []byte(urlPrefix + strings.Repeat("i", 2050))
	longURLSelector, err := json.Marshal(urlPrefix + strings.Repeat("İ", 2050))
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name      string
		capture   Capture
		source    []byte
		selector  json.RawMessage
		normalize string
	}{
		{"normalized UTF-8 width", Capture{Type: "utf8", Len: &two, Normalize: "unicode_lower"}, []byte("İ"), json.RawMessage(`"i"`), "unicode_lower"},
		{"canonical JSON width", Capture{Type: "json", Len: &eight}, []byte(`{ "a":1}`), json.RawMessage(`{"a":1}`), "none"},
		{"numeric encoding width", Capture{Type: "uint_le", Len: &two}, []byte{1, 0}, json.RawMessage(`1`), "none"},
		{"built-in URL source cap", Capture{Type: "https_url", Normalize: "unicode_lower"}, longURLSource, longURLSelector, "unicode_lower"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rule := Rule{Captures: CaptureSet{{Name: "value", Capture: test.capture}}}
			captures, err := BuildCaptures(rule, []CaptureInput{{Present: true, Raw: test.source}})
			if err != nil {
				t.Fatalf("admission conversion: %v", err)
			}
			declaration := Declaration{Lookup: Lookup{Indexes: []Index{{Name: "value", Capture: "value", Mode: "exact", Normalize: test.normalize}}}}
			entries, err := IndexEntries(declaration, captures)
			if err != nil || len(entries) != 1 {
				t.Fatalf("IndexEntries = %v, %v", entries, err)
			}
			keys, err := SelectorKeys(test.capture, MemberMatchExact, test.selector, "exact", "none", "present", test.normalize)
			if err != nil || len(keys) != 1 || !bytes.Equal(keys[0], entries[0].Key) {
				t.Fatalf("selector K=%q admission K=%q error=%v", keys, entries[0].Key, err)
			}
		})
	}
}
