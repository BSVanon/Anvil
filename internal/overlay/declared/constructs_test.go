package declared

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestNestedTemplatesShareTemplateCaps(t *testing.T) {
	build := func(over bool) []byte {
		return encodedDeclaration(t, func(d *Declaration) {
			field := 0
			d.Admission.Rules[0].Script = Script{PushDrop: &FieldScript{FieldsMin: 1, FieldsMax: 1}}
			d.Admission.Rules[0].Checks = []Check{}
			d.Lookup.Record, d.Lookup.Indexes, d.Lookup.Selectors = []string{}, []Index{}, []Selector{}
			d.Lookup.Legacy = Legacy{Metadata: "omit"}
			d.Admission.Rules[0].Captures = CaptureSet{{Name: "blob", Capture: Capture{From: CaptureSource{Field: &field}, Type: "bytes"}}}
			for _, name := range []string{"first", "second"} {
				parts := []TemplatePart{{Raw: &name, Len: uintPointerForTest(maxPartLength)}, {Raw: stringPointer(name + "_tail"), Len: uintPointerForTest(maxPartLength)}}
				if over && name == "second" {
					parts = append(parts, TemplatePart{Raw: stringPointer("extra"), Len: uintPointerForTest(1)})
				}
				source := "blob"
				d.Admission.Rules[0].Captures = append(d.Admission.Rules[0].Captures, NamedCapture{Name: name, Capture: Capture{
					From: CaptureSource{Capture: &source, NestedTemplate: &TemplateScript{Parts: parts, Trailing: "none"}}, Type: "bytes", Optional: true,
				}})
			}
		})
	}
	if _, err := Parse(build(false)); err != nil {
		t.Fatalf("nested templates at combined cap: %v", err)
	}
	if _, err := Parse(build(true)); err == nil || errorCode(err) != CodeCapExceeded {
		t.Fatalf("nested templates over combined cap error=%v", err)
	}
}

func TestValidDeclarationAtJSONDepthTwelve(t *testing.T) {
	data := encodedDeclaration(t, func(d *Declaration) {
		d.Lookup.Legacy = Legacy{Metadata: "fields", Fields: []LegacyField{{
			Name: "nested", Literal: &TypedLiteral{JSON: json.RawMessage(`[[[[[[0]]]]]]`)},
		}}}
	})
	if _, err := Parse(data); err != nil {
		t.Fatalf("valid declaration at JSON depth 12: %v", err)
	}
}

func TestRejectsNullPathFractionalIntAndExtremeFieldIndex(t *testing.T) {
	t.Run("null_path", func(t *testing.T) {
		data := declarationWithJSONPath(1)(t)
		data = []byte(strings.Replace(string(data), `"json_path":["key"]`, `"json_path":[null]`, 1))
		if _, err := Parse(data); err == nil || errorCode(err) != CodeInvalid {
			t.Fatalf("error=%v, want invalid", err)
		}
	})
	t.Run("fractional_int", func(t *testing.T) {
		data := encodedDeclaration(t, func(d *Declaration) {
			resetRuleReferences(d)
			number := json.Number("1.5")
			d.Admission.Rules[0].Captures = CaptureSet{{Name: "value", Capture: Capture{
				From: CaptureSource{Literal: &Scalar{Number: &number}}, Type: "int",
			}}}
		})
		if _, err := Parse(data); err == nil || errorCode(err) != CodeInvalid {
			t.Fatalf("error=%v, want invalid", err)
		}
	})
	t.Run("extreme_field_index", func(t *testing.T) {
		data := encodedDeclaration(t, func(d *Declaration) {
			resetRuleReferences(d)
			index := -int(^uint(0)>>1) - 1
			d.Admission.Rules[0].Captures = CaptureSet{{Name: "value", Capture: Capture{
				From: CaptureSource{Field: &index}, Type: "bytes",
			}}}
		})
		if _, err := Parse(data); err == nil || errorCode(err) != CodeCapExceeded {
			t.Fatalf("error=%v, want cap_exceeded", err)
		}
	})
}

func TestParityConstructsParseTogether(t *testing.T) {
	data := encodedDeclaration(t, func(d *Declaration) {
		field := 0
		d.Admission.Rules[0].Script = Script{OpReturn: &OpReturnScript{
			Safe: boolPointer(true), FieldsMin: 1, FieldsMax: 1, Trailing: "stop_at_nonpush",
		}}
		document := "document"
		path := JSONPath{{Key: stringPointer("value")}}
		zero := json.Number("0")
		text := "ABC"
		max := uint64(64)
		eight := uint64(8)
		d.Admission.Rules[0].Captures = CaptureSet{
			{Name: document, Capture: Capture{From: CaptureSource{Field: &field}, Type: "json_any"}},
			{Name: "value", Capture: Capture{From: CaptureSource{Capture: &document, JSONPath: &path}, Type: "int", Optional: true, Default: &TypedLiteral{Num: &zero}}},
			{Name: "token", Capture: Capture{From: CaptureSource{Literal: &Scalar{String: &text}}, Type: "utf8", Normalize: "unicode_upper"}},
			{Name: "locking_script", Capture: Capture{From: CaptureSource{Capture: stringPointer("token"), NestedTemplate: &TemplateScript{
				Parts: []TemplatePart{{Raw: stringPointer("amount"), Len: &eight}, {VarintPush: stringPointer("locking_script"), LenMax: &max}}, Trailing: "none",
			}}, Type: "bytes", Optional: true}},
		}
		one, four := uint64(1), uint64(4)
		d.Admission.Rules[0].Checks = []Check{{Op: "ascii_shape", A: stringPointer("token"), Class: stringPointer("upper_alnum"), LenMin: &one, LenMax: &four}}
		d.Lookup.Record = []string{"value", "token", "locking_script"}
		d.Lookup.Indexes = []Index{{Name: "by_token", Capture: "token", Mode: "lower", Normalize: "unicode_lower"}}
		d.Lookup.Selectors = []Selector{{Field: "token", Type: "string", Index: stringPointer("by_token"), Match: "unicode_equal_fold", Presence: "nonempty", Trim: "unicode_space", Normalize: "unicode_lower"}}
		d.Lookup.UnknownFields = "ignore"
		d.Lookup.IgnoredFields = []QueryMember{{Field: "unused", Type: "string"}}
		d.Lookup.ListAll = &ListAll{Field: "list", Value: "all", Mode: "ignore"}
		d.Lookup.Order = Order{Mode: "admitted_desc", Tie: "primary_key_lex"}
		d.Lookup.Paging = &Paging{LimitField: "limit", OffsetField: "offset", Default: 100, Max: 500, Coerce: "clamp"}
		d.Lookup.Legacy = Legacy{Metadata: "fields", Fields: []LegacyField{
			{Name: "outpoint", Literal: &TypedLiteral{Str: stringPointer("")}},
			{Name: "tokenId", Capture: stringPointer("token"), OmitIfAbsent: true},
			{Name: "vaultSats", Literal: &TypedLiteral{Num: &zero}},
		}}
	})
	declaration, err := Parse(data)
	if err != nil {
		t.Fatalf("Parse parity constructs: %v", err)
	}
	selector := declaration.Lookup.Selectors[0]
	if declaration.Lookup.UnknownFields != "ignore" || declaration.Lookup.ListAll.Mode != "ignore" || selector.Presence != "nonempty" || declaration.Lookup.Paging.Coerce != "clamp" {
		t.Fatalf("query policy was not retained: %#v", declaration.Lookup)
	}
}

func TestQueryPolicyReviewExamplesAreDeclarable(t *testing.T) {
	declaration := fixtureDeclaration(t, "tm_test_tagged.json")
	declaration.Lookup.UnknownFields = "ignore"
	declaration.Lookup.IgnoredFields = []QueryMember{{Field: "list", Type: "string"}}
	declaration.Lookup.ListAll = nil
	declaration.Lookup.Paging = &Paging{LimitField: "limit", OffsetField: "offset", Default: 100, Max: 500, Coerce: "clamp"}
	field := "tag"
	index := "by_tag"
	declaration.Lookup.Indexes = []Index{{Name: index, Capture: field, Mode: "exact"}}
	declaration.Lookup.Selectors = []Selector{
		{Field: "tokenId", Type: "string", Index: &index, Match: "exact", Presence: "nonempty"},
		{Field: "tick", Type: "string", Index: &index, Match: "exact", Presence: "nonempty"},
	}
	data, err := json.Marshal(declaration)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := Parse(data)
	if err != nil {
		t.Fatalf("Parse review-example policy: %v", err)
	}
	if parsed.Lookup.UnknownFields != "ignore" || parsed.Lookup.Paging.Coerce != "clamp" || parsed.Lookup.Selectors[0].Presence != "nonempty" {
		t.Fatalf("review-example policy lost: %#v", parsed.Lookup)
	}
}

func uintPointerForTest(value int) *uint64 {
	converted := uint64(value)
	return &converted
}
