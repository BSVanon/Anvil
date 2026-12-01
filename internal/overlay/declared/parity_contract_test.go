package declared

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestTextOperationsRequireDefinedStrings(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Declaration)
	}{
		{
			name: "multi normalization",
			mutate: func(d *Declaration) {
				setSingleCaptureLookup(d, "json", Index{Mode: "multi", Normalize: "unicode_lower"})
			},
		},
		{
			name: "multi equal fold",
			mutate: func(d *Declaration) {
				setSingleCaptureLookup(d, "json_any", Index{Mode: "multi"})
				d.Lookup.Selectors[0].Match = "unicode_equal_fold"
				d.Lookup.Selectors[0].Multi = stringPointer("any")
				d.Lookup.Selectors[0].MultiModeField = stringPointer("mode")
			},
		},
		{
			name: "structured protocol lower index",
			mutate: func(d *Declaration) {
				setSingleCaptureLookup(d, "wallet_protocol", Index{Mode: "lower", Normalize: "unicode_lower"})
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := Parse(encodedDeclaration(t, test.mutate))
			if err == nil || errorCode(err) != CodeInvalid {
				t.Fatalf("error=%v, want invalid", err)
			}
		})
	}
}

func TestOutpointSelectorRequiresDeclaredForms(t *testing.T) {
	valid := encodedDeclaration(t, func(d *Declaration) {
		resetRuleReferences(d)
		d.Lookup.Selectors = []Selector{{
			Field: "outpoint", Type: "string", Outpoint: boolPointer(true), OutpointForms: []string{"underscore"},
			Presence: "nonempty", Trim: "unicode_space",
		}}
	})
	declaration, err := Parse(valid)
	if err != nil {
		t.Fatalf("underscore-only outpoint selector: %v", err)
	}
	if got := declaration.Lookup.Selectors[0].OutpointForms; len(got) != 1 || got[0] != "underscore" {
		t.Fatalf("outpoint forms=%v", got)
	}

	missing := encodedDeclaration(t, func(d *Declaration) {
		resetRuleReferences(d)
		d.Lookup.Selectors = []Selector{{Field: "outpoint", Type: "string", Outpoint: boolPointer(true)}}
	})
	if _, err := Parse(missing); err == nil || errorCode(err) != CodeInvalid {
		t.Fatalf("missing forms error=%v, want invalid", err)
	}
}

func TestTypedRecordDeclaration(t *testing.T) {
	data := encodedDeclaration(t, func(d *Declaration) {
		field := 0
		maker := "maker"
		path := JSONPath{{Key: &maker}}
		amount := "amount"
		amountPath := JSONPath{{Key: &amount}}
		d.Admission.Rules[0].Script = Script{OpReturn: &OpReturnScript{Safe: boolPointer(true), FieldsMin: 1, FieldsMax: 1}}
		resetRuleReferences(d)
		d.Admission.Rules[0].Captures = CaptureSet{
			{Name: "terms", Capture: Capture{From: CaptureSource{Field: &field}, Type: "typed_record", Fields: []TypedRecordField{
				{Name: "maker", Type: "string"},
				{Name: "offering", Type: "raw"},
				{Name: "requesting", Type: "raw"},
				{Name: "refundHeight", Type: "int64"},
				{Name: "offerVout", Type: "int64"},
				{Name: "amount", Type: "raw"},
			}}},
			{Name: "maker", Capture: Capture{From: CaptureSource{Capture: stringPointer("terms"), JSONPath: &path}, Type: "utf8", Optional: true}},
			{Name: "amount_text", Capture: Capture{From: CaptureSource{Capture: stringPointer("terms"), JSONPath: &amountPath}, Type: "uint_text", Optional: true, LeadingZeros: "refuse"}},
		}
		d.Lookup.Record = []string{"terms", "maker", "amount_text"}
	})
	declaration, err := Parse(data)
	if err != nil {
		t.Fatalf("typed record: %v", err)
	}
	if got := declaration.Admission.Rules[0].Captures[0].Capture.Fields; len(got) != 6 || got[4].Type != "int64" || got[5].Type != "raw" {
		t.Fatalf("typed record fields=%v", got)
	}
}

func TestTypedRecordFieldCapAndShape(t *testing.T) {
	build := func(fields []TypedRecordField) []byte {
		return encodedDeclaration(t, func(d *Declaration) {
			field := 0
			resetRuleReferences(d)
			d.Admission.Rules[0].Captures = CaptureSet{{Name: "record", Capture: Capture{
				From: CaptureSource{Field: &field}, Type: "typed_record", Fields: fields,
			}}}
		})
	}
	fields := make([]TypedRecordField, maxTypedRecordFields)
	for i := range fields {
		fields[i] = TypedRecordField{Name: "field_" + string(rune('a'+i)), Type: "raw"}
	}
	if _, err := Parse(build(fields)); err != nil {
		t.Fatalf("typed record at field cap: %v", err)
	}
	over := append(append([]TypedRecordField(nil), fields...), TypedRecordField{Name: "over", Type: "raw"})
	if _, err := Parse(build(over)); err == nil || errorCode(err) != CodeCapExceeded {
		t.Fatalf("typed record over field cap error=%v", err)
	}
	bad := []TypedRecordField{{Name: "maker", Type: "string"}, {Name: "MAKER", Type: "raw"}}
	if _, err := Parse(build(bad)); err == nil || errorCode(err) != CodeInvalid {
		t.Fatalf("fold-duplicate field error=%v", err)
	}
}

func TestOpReturnExtraFieldsPolicy(t *testing.T) {
	data := encodedDeclaration(t, func(d *Declaration) {
		d.Admission.Rules[0].Script = Script{OpReturn: &OpReturnScript{
			Safe: boolPointer(true), FieldsMin: 3, FieldsMax: 3, Trailing: "stop_at_nonpush", ExtraFields: "ignore",
		}}
		resetRuleReferences(d)
	})
	declaration, err := Parse(data)
	if err != nil {
		t.Fatalf("ignore extra OP_RETURN fields: %v", err)
	}
	if got := declaration.Admission.Rules[0].Script.OpReturn.ExtraFields; got != "ignore" {
		t.Fatalf("extra_fields=%q", got)
	}
}

func TestAnyPushAndDelimitedCaptureAreDeclarable(t *testing.T) {
	data := encodedDeclaration(t, func(d *Declaration) {
		payload := "payload"
		length := uint64(64)
		d.Admission.Rules[0].Script = Script{Template: &TemplateScript{Parts: []TemplatePart{{
			Push: &payload, LenMin: uintPointerForTest(1), LenMax: &length, Encoding: "any",
		}}}}
		resetRuleReferences(d)
		d.Admission.Rules[0].Captures = CaptureSet{
			{Name: "payload", Capture: Capture{From: CaptureSource{Slot: &payload}, Type: "bytes"}},
			{Name: "object", Capture: Capture{From: CaptureSource{Capture: &payload, Delimited: &DelimitedCapture{
				StartHex: "7b22", EndHex: "227d", MaxScan: 64, Search: "bytes",
			}}, Type: "json", Optional: true}},
		}
		d.Lookup.Record = []string{"object"}
	})
	declaration, err := Parse(data)
	if err != nil {
		t.Fatalf("any push and delimited capture: %v", err)
	}
	part := declaration.Admission.Rules[0].Script.Template.Parts[0]
	if part.Encoding != "any" || declaration.Admission.Rules[0].Captures[1].Capture.From.Delimited == nil {
		t.Fatalf("constructs not retained: %#v", declaration.Admission.Rules[0])
	}
}

func TestEmptyCompatibilityFieldsRoundTrip(t *testing.T) {
	data := encodedDeclaration(t, func(d *Declaration) {
		d.Lookup.Legacy = Legacy{Metadata: "fields", Fields: []LegacyField{}}
	})
	first, err := Parse(data)
	if err != nil {
		t.Fatalf("first parse: %v", err)
	}
	encoded, err := json.Marshal(first)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if _, err := Parse(encoded); err != nil {
		t.Fatalf("reparse: %v", err)
	}
}

func TestNestedTemplateChainCap(t *testing.T) {
	build := func(depth int) []byte {
		return encodedDeclaration(t, func(d *Declaration) {
			field := 0
			resetRuleReferences(d)
			d.Admission.Rules[0].Captures = CaptureSet{{Name: "level_0", Capture: Capture{From: CaptureSource{Field: &field}, Type: "bytes"}}}
			for level := 1; level <= depth; level++ {
				name := "level_" + string(rune('0'+level))
				previous := "level_" + string(rune('0'+level-1))
				length := uint64(1)
				d.Admission.Rules[0].Captures = append(d.Admission.Rules[0].Captures, NamedCapture{Name: name, Capture: Capture{
					From: CaptureSource{Capture: &previous, NestedTemplate: &TemplateScript{Parts: []TemplatePart{{Raw: &name, Len: &length}}, Trailing: "none"}},
					Type: "bytes", Optional: true,
				}})
			}
		})
	}
	if _, err := Parse(build(2)); err != nil {
		t.Fatalf("chain at cap: %v", err)
	}
	if _, err := Parse(build(3)); err == nil || errorCode(err) != CodeCapExceeded || !strings.Contains(err.Error(), "chain") {
		t.Fatalf("chain over cap error=%v", err)
	}
}

func setSingleCaptureLookup(d *Declaration, typ string, index Index) {
	field := 0
	resetRuleReferences(d)
	d.Admission.Rules[0].Captures = CaptureSet{{Name: "value", Capture: Capture{From: CaptureSource{Field: &field}, Type: typ}}}
	d.Lookup.Record = []string{"value"}
	index.Name = "by_value"
	index.Capture = "value"
	d.Lookup.Indexes = []Index{index}
	d.Lookup.Selectors = []Selector{{Field: "value", Type: selectorJSONType(typ), Index: stringPointer("by_value")}}
}
