package declared

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestDeclarationWideCaps(t *testing.T) {
	tests := []struct {
		name string
		at   func(*testing.T, int) []byte
		cap  int
	}{
		{"captures across all rules", totalCapturesDeclaration, maxTotalCaptures},
		{"checks across all rules", totalChecksDeclaration, maxTotalChecks},
		{"crypto checks", cryptoChecksDeclaration, maxCryptoChecks},
		{"json captures", jsonCapturesDeclaration, maxJSONCaptures},
		{"json_path steps", jsonPathStepsDeclaration, maxJSONPathSteps},
		{"variable bytes per template", templateVariableDeclaration, maxTemplateVariable},
		{"in.values", inValuesDeclaration, maxInValues},
		{"exclusive groups", exclusiveGroupsDeclaration, maxExclusiveGroups},
		{"exclusive members", exclusiveMembersDeclaration, maxExclusiveMembers},
		{"field count", fieldCountDeclaration, maxFields},
		{"ignored_fields", ignoredFieldsDeclaration, maxIgnoredFields},
		{"legacy fields", legacyFieldsDeclaration, maxLegacyFields},
		{"ascii_shape segments", shapeSegmentsDeclaration, maxShapeSegments},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := Parse(test.at(t, test.cap)); err != nil {
				t.Fatalf("at cap: %v", err)
			}
			_, err := Parse(test.at(t, test.cap+1))
			if err == nil || errorCode(err) != CodeCapExceeded {
				t.Fatalf("over cap error=%v, want cap_exceeded", err)
			}
			if !strings.Contains(err.Error(), strings.Fields(test.name)[0]) {
				t.Fatalf("over cap message %q does not name %q", err, test.name)
			}
		})
	}
}

func totalCapturesDeclaration(t *testing.T, total int) []byte {
	return encodedDeclaration(t, func(d *Declaration) {
		resetRuleReferences(d)
		d.Admission.Rules = rulesForTotal(d.Admission.Rules[0], total, maxCaptures)
		remaining := total
		for i := range d.Admission.Rules {
			count := min(remaining, maxCaptures)
			d.Admission.Rules[i].Captures = byteCaptures(count)
			remaining -= count
		}
	})
}

func totalChecksDeclaration(t *testing.T, total int) []byte {
	return encodedDeclaration(t, func(d *Declaration) {
		name := setFieldCaptures(d, 1)[0]
		d.Admission.Rules = rulesForTotal(d.Admission.Rules[0], total, maxChecks)
		zero := json.Number("0")
		checks := func(count int) []Check {
			out := make([]Check, count)
			for i := range out {
				out[i] = Check{Op: "len", A: &name, Min: &zero}
			}
			return out
		}
		remaining := total
		for i := range d.Admission.Rules {
			count := min(remaining, maxChecks)
			d.Admission.Rules[i].Checks = checks(count)
			remaining -= count
		}
	})
}

func cryptoChecksDeclaration(t *testing.T, total int) []byte {
	return encodedDeclaration(t, func(d *Declaration) {
		field := 0
		name := "certificate"
		d.Admission.Rules[0].Script = Script{PushDrop: &FieldScript{FieldsMin: 1, FieldsMax: 1}}
		d.Admission.Rules[0].Captures = CaptureSet{{Name: name, Capture: Capture{From: CaptureSource{Field: &field}, Type: "certificate"}}}
		d.Admission.Rules[0].Checks = make([]Check, total)
		for i := range d.Admission.Rules[0].Checks {
			d.Admission.Rules[0].Checks[i] = Check{Op: "brc52_certificate", A: &name}
		}
		d.Lookup.Record, d.Lookup.Indexes, d.Lookup.Selectors = []string{}, []Index{}, []Selector{}
		d.Lookup.Legacy = Legacy{Metadata: "omit"}
	})
}

func jsonCapturesDeclaration(t *testing.T, total int) []byte {
	return encodedDeclaration(t, func(d *Declaration) {
		field := 0
		resetRuleReferences(d)
		d.Admission.Rules[0].Script = Script{PushDrop: &FieldScript{FieldsMin: 1, FieldsMax: 1}}
		for i := 0; i < total; i++ {
			d.Admission.Rules[0].Captures = append(d.Admission.Rules[0].Captures, NamedCapture{
				Name: fmt.Sprintf("document_%d", i), Capture: Capture{From: CaptureSource{Field: &field}, Type: "json_any"},
			})
		}
	})
}

func jsonPathStepsDeclaration(t *testing.T, total int) []byte {
	return encodedDeclaration(t, func(d *Declaration) {
		field := 0
		resetRuleReferences(d)
		d.Admission.Rules[0].Script = Script{PushDrop: &FieldScript{FieldsMin: 1, FieldsMax: 1}}
		d.Admission.Rules[0].Captures = CaptureSet{{Name: "document", Capture: Capture{From: CaptureSource{Field: &field}, Type: "json"}}}
		for total > 0 {
			count := min(total, maxJSONPathDepth)
			path := make(JSONPath, count)
			for i := range path {
				key := "x"
				path[i] = PathElement{Key: &key}
			}
			name := fmt.Sprintf("value_%d", len(d.Admission.Rules[0].Captures))
			source := "document"
			d.Admission.Rules[0].Captures = append(d.Admission.Rules[0].Captures, NamedCapture{
				Name: name, Capture: Capture{From: CaptureSource{Capture: &source, JSONPath: &path}, Type: "utf8", Optional: true},
			})
			total -= count
		}
	})
}

func templateVariableDeclaration(t *testing.T, total int) []byte {
	return encodedDeclaration(t, func(d *Declaration) {
		parts := make([]TemplatePart, 0, (total+maxPartLength-1)/maxPartLength)
		for total > 0 {
			length := min(total, maxPartLength)
			value := uint64(length)
			name := fmt.Sprintf("slot_%d", len(parts))
			parts = append(parts, TemplatePart{Push: &name, Len: &value})
			total -= length
		}
		setBareTemplate(d, parts)
	})
}

func inValuesDeclaration(t *testing.T, total int) []byte {
	return encodedDeclaration(t, func(d *Declaration) {
		name := setFieldCaptures(d, 1)[0]
		values := make([]Scalar, total)
		for i := range values {
			value := fmt.Sprintf("v%d", i)
			values[i].String = &value
		}
		d.Admission.Rules[0].Captures[0].Capture.Type = "utf8"
		d.Admission.Rules[0].Checks = []Check{{Op: "in", A: &name, Values: &values}}
	})
}

func exclusiveGroupsDeclaration(t *testing.T, total int) []byte {
	return encodedDeclaration(t, func(d *Declaration) {
		configureSelectors(d, 2)
		d.Lookup.Exclusive = make([][]string, total)
		for i := range d.Lookup.Exclusive {
			d.Lookup.Exclusive[i] = []string{"field_0", "field_1"}
		}
	})
}

func exclusiveMembersDeclaration(t *testing.T, total int) []byte {
	return encodedDeclaration(t, func(d *Declaration) {
		configureSelectors(d, total)
		group := make([]string, total)
		for i := range group {
			group[i] = fmt.Sprintf("field_%d", i)
		}
		d.Lookup.Exclusive = [][]string{group}
	})
}

func fieldCountDeclaration(t *testing.T, total int) []byte {
	return encodedDeclaration(t, func(d *Declaration) {
		d.Admission.Rules[0].Script = Script{OpReturn: &OpReturnScript{Safe: boolPointer(true), FieldsMin: 0, FieldsMax: total}}
		resetRuleReferences(d)
	})
}

func ignoredFieldsDeclaration(t *testing.T, total int) []byte {
	return encodedDeclaration(t, func(d *Declaration) {
		d.Lookup.IgnoredFields = make([]QueryMember, total)
		for i := range d.Lookup.IgnoredFields {
			d.Lookup.IgnoredFields[i] = QueryMember{Field: fmt.Sprintf("ignored_%d", i), Type: "string"}
		}
	})
}

func legacyFieldsDeclaration(t *testing.T, total int) []byte {
	return encodedDeclaration(t, func(d *Declaration) {
		name := setFieldCaptures(d, 1)[0]
		d.Lookup.Legacy = Legacy{Metadata: "fields", Fields: make([]LegacyField, total)}
		for i := range d.Lookup.Legacy.Fields {
			d.Lookup.Legacy.Fields[i] = LegacyField{Name: fmt.Sprintf("field_%d", i), Capture: &name}
		}
	})
}

func shapeSegmentsDeclaration(t *testing.T, total int) []byte {
	return encodedDeclaration(t, func(d *Declaration) {
		name := setFieldCaptures(d, 1)[0]
		d.Admission.Rules[0].Captures[0].Capture.Type = "utf8"
		segments := make([]ShapeSegment, total)
		for i := range segments {
			literal := "x"
			segments[i].Literal = &literal
		}
		d.Admission.Rules[0].Checks = []Check{{Op: "ascii_shape", A: &name, Segments: &segments}}
	})
}

func rulesForTotal(base Rule, total, perRule int) []Rule {
	count := (total + perRule - 1) / perRule
	rules := make([]Rule, count)
	for i := range rules {
		rules[i] = base
		rules[i].Name = fmt.Sprintf("rule_%d", i)
	}
	return rules
}

func byteCaptures(count int) CaptureSet {
	field := 0
	out := make(CaptureSet, count)
	for i := range out {
		out[i] = NamedCapture{Name: fmt.Sprintf("capture_%d", i), Capture: Capture{From: CaptureSource{Field: &field}, Type: "bytes"}}
	}
	return out
}

func configureSelectors(d *Declaration, count int) {
	name := setFieldCaptures(d, 1)[0]
	index := "by_value"
	d.Lookup.Indexes = []Index{{Name: index, Capture: name, Mode: "exact"}}
	d.Lookup.Selectors = make([]Selector, count)
	for i := range d.Lookup.Selectors {
		d.Lookup.Selectors[i] = Selector{Field: fmt.Sprintf("field_%d", i), Type: "string", Index: &index, Match: "exact"}
	}
}
