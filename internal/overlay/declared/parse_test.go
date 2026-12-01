package declared

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func readFixture(t *testing.T, path ...string) []byte {
	t.Helper()
	parts := append([]string{"testdata"}, path...)
	data, err := os.ReadFile(filepath.Join(parts...))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	return data
}

func fixtureDeclaration(t *testing.T, name string) *Declaration {
	t.Helper()
	declaration, err := Parse(readFixture(t, "valid", name))
	if err != nil {
		t.Fatalf("parse fixture %s: %v", name, err)
	}
	return declaration
}

func TestValidFixturesRoundTrip(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("testdata", "valid", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 4 {
		t.Fatalf("valid fixture count = %d, want 4", len(files))
	}
	for _, file := range files {
		t.Run(filepath.Base(file), func(t *testing.T) {
			data, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			first, err := Parse(data)
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			encoded, err := json.Marshal(first)
			if err != nil {
				t.Fatalf("Marshal: %v", err)
			}
			second, err := Parse(encoded)
			if err != nil {
				t.Fatalf("Parse(marshaled): %v", err)
			}
			if !reflect.DeepEqual(first, second) {
				t.Fatalf("round trip differs\nfirst: %#v\nsecond: %#v", first, second)
			}
		})
	}
}

func TestParseRefusalCodes(t *testing.T) {
	tests := []struct {
		file string
		code Code
	}{
		{"bad_name.json", CodeBadName},
		{"invalid.json", CodeInvalid},
		{"member_case_top.json", CodeInvalid},
		{"member_case_metadata.json", CodeInvalid},
		{"member_case_rule.json", CodeInvalid},
		{"member_case_custom.json", CodeInvalid},
		{"member_match_empty.json", CodeInvalid},
		{"member_match_null.json", CodeInvalid},
		{"default_bytes_length.json", CodeInvalid},
		{"default_utf8_invalid.json", CodeInvalid},
		{"default_hex_length.json", CodeInvalid},
		{"default_pubkey_short.json", CodeInvalid},
		{"default_pubkey_off_curve.json", CodeInvalid},
		{"default_uint_le_width.json", CodeInvalid},
		{"default_varint_truncated.json", CodeInvalid},
		{"default_uint_string_nondigit.json", CodeInvalid},
		{"default_uint_text_leading_zeros.json", CodeInvalid},
		{"default_uint_text_nondigit.json", CodeInvalid},
		{"default_int_overflow.json", CodeInvalid},
		{"default_json_scalar.json", CodeInvalid},
		{"default_json_any_form.json", CodeInvalid},
		{"default_typed_record.json", CodeInvalid},
		{"default_https_url_scheme.json", CodeInvalid},
		{"default_p2pkh_length.json", CodeInvalid},
		{"default_wallet_protocol.json", CodeInvalid},
		{"default_certificate.json", CodeInvalid},
		{"cap_exceeded.json", CodeCapExceeded},
		{"unsupported_version.json", CodeUnsupportedVersion},
	}
	for _, test := range tests {
		t.Run(test.file, func(t *testing.T) {
			_, err := Parse(readFixture(t, "invalid", test.file))
			if err == nil || errorCode(err) != test.code {
				t.Fatalf("Parse error = %v, want code %s", err, test.code)
			}
		})
	}
}

func TestDuplicateJSONKeys(t *testing.T) {
	base := readFixture(t, "valid", "tm_test_tagged.json")
	depthOne := []byte(`{"anvil_topic":1,"anvil_topic":1}`)
	depthFive := []byte(strings.Replace(string(base),
		`"script": {"op_return":`, `"script": {"op_return":{"safe":true,"fields_min":1,"fields_max":1},"op_return":`, 1))
	for name, data := range map[string][]byte{"depth_one": depthOne, "depth_five": depthFive} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse(data)
			if err == nil || errorCode(err) != CodeInvalid || !strings.Contains(err.Error(), "duplicate JSON key") {
				t.Fatalf("Parse error = %v, want duplicate-key invalid", err)
			}
		})
	}
}

func TestParseRejectsUnknownAndTrailingData(t *testing.T) {
	data := readFixture(t, "valid", "tm_test_tagged.json")
	unknown := []byte(strings.Replace(string(data), `"version": "1.0.0",`, `"version": "1.0.0", "extra": true,`, 1))
	for name, input := range map[string][]byte{
		"unknown":  unknown,
		"trailing": append(append([]byte(nil), data...), []byte(` {}`)...),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse(input)
			if err == nil || errorCode(err) != CodeInvalid {
				t.Fatalf("Parse error = %v, want invalid", err)
			}
		})
	}
}

func TestFixedGrammarMembersAreExact(t *testing.T) {
	base := string(readFixture(t, "valid", "tm_test_tagged.json"))
	tests := map[string]string{
		"top":       strings.Replace(base, `"version"`, `"VERSION"`, 1),
		"metadata":  strings.Replace(base, `"shortDescription"`, `"ShortDescription"`, 1),
		"rule":      strings.Replace(base, `"rules"`, `"RULES"`, 1),
		"custom":    strings.Replace(base, `"fields_min"`, `"FIELDS_MIN"`, 1),
		"fold_pair": strings.Replace(base, `"version": "1.0.0",`, `"version": "1.0.0", "VERSION": "2",`, 1),
	}
	for name, input := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(input)); err == nil || errorCode(err) != CodeInvalid {
				t.Fatalf("Parse error=%v, want invalid", err)
			}
		})
	}
}

func TestProtocolNeutralCoverageSources(t *testing.T) {
	declaration := fixtureDeclaration(t, "tm_test_tagged.json")
	value := "neutral"
	declaration.Admission.Rules[0].Captures = append(declaration.Admission.Rules[0].Captures,
		NamedCapture{Name: "script_hex", Capture: Capture{From: CaptureSource{Script: boolPointer(true)}, Type: "hex"}},
		NamedCapture{Name: "target_vout", Capture: Capture{From: CaptureSource{AdmitIndex: boolPointer(true)}, Type: "int"}},
		NamedCapture{Name: "kind", Capture: Capture{From: CaptureSource{Literal: &Scalar{String: &value}}, Type: "utf8"}},
	)
	declaration.Admission.Rules[0].Checks = append(declaration.Admission.Rules[0].Checks,
		Check{Op: "eq", A: stringPointer("kind"), Str: stringPointer("neutral")})
	declaration.Lookup.Record = append(declaration.Lookup.Record, "script_hex", "target_vout", "kind")
	data, err := json.Marshal(declaration)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Parse(data); err != nil {
		t.Fatalf("Parse with neutral coverage sources: %v", err)
	}
}

func TestSelectorFirstGroup(t *testing.T) {
	declaration := fixtureDeclaration(t, "tm_test_template.json")
	group := "identity_choice"
	declaration.Lookup.Selectors[0].FirstGroup = &group
	second := declaration.Lookup.Selectors[0]
	second.Field = "alternateAddress"
	declaration.Lookup.Selectors = append(declaration.Lookup.Selectors, second)
	data, err := json.Marshal(declaration)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Parse(data); err != nil {
		t.Fatalf("Parse first_group: %v", err)
	}
	declaration.Lookup.Selectors = declaration.Lookup.Selectors[:1]
	data, _ = json.Marshal(declaration)
	if _, err := Parse(data); err == nil || errorCode(err) != CodeInvalid {
		t.Fatalf("single-member first_group error = %v, want invalid", err)
	}
}

func TestRequiredGrammarFields(t *testing.T) {
	tests := map[string]func(map[string]any){
		"documentation": func(root map[string]any) { root["documentation"] = "" },
		"fields_min": func(root map[string]any) {
			rule := root["admission"].(map[string]any)["rules"].([]any)[0].(map[string]any)
			delete(rule["script"].(map[string]any)["op_return"].(map[string]any), "fields_min")
		},
		"captures": func(root map[string]any) {
			rule := root["admission"].(map[string]any)["rules"].([]any)[0].(map[string]any)
			delete(rule, "captures")
		},
		"lookup_record": func(root map[string]any) { delete(root["lookup"].(map[string]any), "record") },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			var root map[string]any
			if err := json.Unmarshal(readFixture(t, "valid", "tm_test_tagged.json"), &root); err != nil {
				t.Fatal(err)
			}
			mutate(root)
			data, _ := json.Marshal(root)
			if _, err := Parse(data); err == nil || errorCode(err) != CodeInvalid {
				t.Fatalf("Parse error = %v, want invalid", err)
			}
		})
	}
}

func boolPointer(value bool) *bool       { return &value }
func stringPointer(value string) *string { return &value }
