package declared

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

type capCase struct {
	name           string
	at             func(*testing.T) []byte
	over           func(*testing.T) []byte
	atMayBeInvalid bool
}

func TestParseCaps(t *testing.T) {
	cases := []capCase{
		{"file", fileSized(maxFileBytes), fileSized(maxFileBytes + 1), false},
		{"JSON depth", nestedJSON(maxJSONDepth), nestedJSON(maxJSONDepth + 1), true},
		{"rules", declarationWithRules(maxRules), declarationWithRules(maxRules + 1), false},
		{"template parts", declarationWithParts(maxTemplateParts), declarationWithParts(maxTemplateParts + 1), false},
		{"template literal bytes", declarationWithLiteral(maxTemplateLiteral), declarationWithLiteral(maxTemplateLiteral + 1), false},
		{"push raw len max", declarationWithPartLength(maxPartLength), declarationWithPartLength(maxPartLength + 1), false},
		{"captures", declarationWithCaptures(maxCaptures), declarationWithCaptures(maxCaptures + 1), false},
		{"checks", declarationWithChecks(maxChecks), declarationWithChecks(maxChecks + 1), false},
		{"json path", declarationWithJSONPath(maxJSONPathDepth), declarationWithJSONPath(maxJSONPathDepth + 1), false},
		{"record", declarationWithRecord(maxRecord), declarationWithRecord(maxRecord + 1), false},
		{"indexes", declarationWithIndexes(maxIndexes), declarationWithIndexes(maxIndexes + 1), false},
		{"selectors", declarationWithSelectors(maxSelectors), declarationWithSelectors(maxSelectors + 1), false},
		{"paging max", declarationWithPaging(maxPaging), declarationWithPaging(maxPaging + 1), false},
		{"documentation", declarationWithDocumentation(maxDocumentation), declarationWithDocumentation(maxDocumentation + 1), false},
		{"metadata string", declarationWithMetadata(maxMetadataString), declarationWithMetadata(maxMetadataString + 1), false},
		{"metadata URL", declarationWithMetadataURL(maxMetadataURL), declarationWithMetadataURL(maxMetadataURL + 1), false},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			_, atErr := Parse(test.at(t))
			if atErr != nil && (!test.atMayBeInvalid || errorCode(atErr) == CodeCapExceeded) {
				t.Fatalf("at cap: %v", atErr)
			}
			_, overErr := Parse(test.over(t))
			if overErr == nil || errorCode(overErr) != CodeCapExceeded {
				t.Fatalf("over cap error = %v, want cap_exceeded", overErr)
			}
			if !strings.Contains(overErr.Error(), strings.Fields(test.name)[0]) && test.name != "push raw len max" && test.name != "metadata URL" && test.name != "metadata string" {
				t.Fatalf("over cap message %q does not name %q", overErr, test.name)
			}
		})
	}
}

func cloneFixture(t *testing.T) *Declaration {
	t.Helper()
	original := fixtureDeclaration(t, "tm_test_tagged.json")
	data, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	var cloned Declaration
	if err := decodeStrict(data, &cloned); err != nil {
		t.Fatal(err)
	}
	return &cloned
}

func encodedDeclaration(t *testing.T, mutate func(*Declaration)) []byte {
	t.Helper()
	declaration := cloneFixture(t)
	mutate(declaration)
	data, err := json.Marshal(declaration)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func fileSized(size int) func(*testing.T) []byte {
	return func(t *testing.T) []byte {
		data := encodedDeclaration(t, func(*Declaration) {})
		if len(data) > size {
			t.Fatalf("base declaration length %d exceeds target %d", len(data), size)
		}
		return append(data, []byte(strings.Repeat(" ", size-len(data)))...)
	}
}

func nestedJSON(depth int) func(*testing.T) []byte {
	return func(*testing.T) []byte {
		arrays := depth - 1
		return []byte(`{"anvil_topic":1,"x":` + strings.Repeat("[", arrays) + "0" + strings.Repeat("]", arrays) + "}")
	}
}

func declarationWithRules(count int) func(*testing.T) []byte {
	return func(t *testing.T) []byte {
		return encodedDeclaration(t, func(d *Declaration) {
			base := d.Admission.Rules[0]
			d.Admission.Rules = make([]Rule, count)
			for i := range d.Admission.Rules {
				d.Admission.Rules[i] = base
				d.Admission.Rules[i].Name = fmt.Sprintf("rule_%d", i)
			}
		})
	}
}

func declarationWithParts(count int) func(*testing.T) []byte {
	return func(t *testing.T) []byte {
		return encodedDeclaration(t, func(d *Declaration) {
			parts := make([]TemplatePart, count)
			for i := range parts {
				value := "00"
				parts[i].Hex = &value
			}
			setBareTemplate(d, parts)
		})
	}
}

func declarationWithLiteral(bytes int) func(*testing.T) []byte {
	return func(t *testing.T) []byte {
		return encodedDeclaration(t, func(d *Declaration) {
			value := strings.Repeat("00", bytes)
			setBareTemplate(d, []TemplatePart{{Hex: &value}})
		})
	}
}

func declarationWithPartLength(length int) func(*testing.T) []byte {
	return func(t *testing.T) []byte {
		return encodedDeclaration(t, func(d *Declaration) {
			value := uint64(length)
			slot := "payload"
			setBareTemplate(d, []TemplatePart{{Push: &slot, Len: &value}})
		})
	}
}

func setBareTemplate(d *Declaration, parts []TemplatePart) {
	d.Admission.Rules[0].Script = Script{Template: &TemplateScript{Parts: parts}}
	resetRuleReferences(d)
}

func resetRuleReferences(d *Declaration) {
	d.Admission.Rules[0].Captures = CaptureSet{}
	d.Admission.Rules[0].Checks = []Check{}
	d.Lookup.Record = []string{}
	d.Lookup.Indexes = []Index{}
	d.Lookup.Selectors = []Selector{}
	d.Lookup.Legacy = Legacy{Metadata: "omit"}
}

func setFieldCaptures(d *Declaration, count int) []string {
	d.Admission.Rules[0].Script = Script{PushDrop: &FieldScript{FieldsMin: 1, FieldsMax: 1}}
	resetRuleReferences(d)
	d.Admission.Rules[0].Captures = make(CaptureSet, count)
	names := make([]string, count)
	field := 0
	for i := range d.Admission.Rules[0].Captures {
		name := fmt.Sprintf("capture_%d", i)
		names[i] = name
		d.Admission.Rules[0].Captures[i] = NamedCapture{Name: name, Capture: Capture{From: CaptureSource{Field: &field}, Type: "bytes"}}
	}
	return names
}

func declarationWithCaptures(count int) func(*testing.T) []byte {
	return func(t *testing.T) []byte {
		return encodedDeclaration(t, func(d *Declaration) { setFieldCaptures(d, count) })
	}
}

func declarationWithChecks(count int) func(*testing.T) []byte {
	return func(t *testing.T) []byte {
		return encodedDeclaration(t, func(d *Declaration) {
			names := setFieldCaptures(d, 1)
			d.Admission.Rules[0].Checks = make([]Check, count)
			zero := json.Number("0")
			for i := range d.Admission.Rules[0].Checks {
				d.Admission.Rules[0].Checks[i] = Check{Op: "len", A: &names[0], Min: &zero}
			}
		})
	}
}

func declarationWithJSONPath(depth int) func(*testing.T) []byte {
	return func(t *testing.T) []byte {
		return encodedDeclaration(t, func(d *Declaration) {
			resetRuleReferences(d)
			field := 0
			path := make(JSONPath, depth)
			for i := range path {
				key := "key"
				path[i] = PathElement{Key: &key}
			}
			source := "document"
			d.Admission.Rules[0].Script = Script{PushDrop: &FieldScript{FieldsMin: 1, FieldsMax: 1}}
			d.Admission.Rules[0].Captures = CaptureSet{
				{Name: source, Capture: Capture{From: CaptureSource{Field: &field}, Type: "json"}},
				{Name: "value", Capture: Capture{From: CaptureSource{Capture: &source, JSONPath: &path}, Type: "utf8", Optional: true}},
			}
		})
	}
}

func declarationWithRecord(count int) func(*testing.T) []byte {
	return func(t *testing.T) []byte {
		return encodedDeclaration(t, func(d *Declaration) { d.Lookup.Record = setFieldCaptures(d, count) })
	}
}

func declarationWithIndexes(count int) func(*testing.T) []byte {
	return func(t *testing.T) []byte {
		return encodedDeclaration(t, func(d *Declaration) {
			name := setFieldCaptures(d, 1)[0]
			d.Lookup.Indexes = make([]Index, count)
			for i := range d.Lookup.Indexes {
				d.Lookup.Indexes[i] = Index{Name: fmt.Sprintf("index_%d", i), Capture: name, Mode: "exact"}
			}
		})
	}
}

func declarationWithSelectors(count int) func(*testing.T) []byte {
	return func(t *testing.T) []byte {
		return encodedDeclaration(t, func(d *Declaration) {
			name := setFieldCaptures(d, 1)[0]
			index := "by_value"
			match := "exact"
			d.Lookup.Indexes = []Index{{Name: index, Capture: name, Mode: match}}
			d.Lookup.Selectors = make([]Selector, count)
			for i := range d.Lookup.Selectors {
				d.Lookup.Selectors[i] = Selector{Field: fmt.Sprintf("field_%d", i), Type: "string", Index: &index, Match: match}
			}
		})
	}
}

func declarationWithPaging(maximum int) func(*testing.T) []byte {
	return func(t *testing.T) []byte {
		return encodedDeclaration(t, func(d *Declaration) {
			d.Lookup.Paging = &Paging{LimitField: "limit", OffsetField: "offset", Default: 1, Max: uint64(maximum)}
		})
	}
}

func declarationWithDocumentation(length int) func(*testing.T) []byte {
	return func(t *testing.T) []byte {
		return encodedDeclaration(t, func(d *Declaration) { d.Documentation = strings.Repeat("d", length) })
	}
}

func declarationWithMetadata(length int) func(*testing.T) []byte {
	return func(t *testing.T) []byte {
		return encodedDeclaration(t, func(d *Declaration) { d.Metadata.Name = strings.Repeat("n", length) })
	}
}

func declarationWithMetadataURL(length int) func(*testing.T) []byte {
	return func(t *testing.T) []byte {
		return encodedDeclaration(t, func(d *Declaration) {
			prefix := "https://example.com/"
			value := prefix + strings.Repeat("u", length-len(prefix))
			d.Metadata.IconURL = &value
		})
	}
}
