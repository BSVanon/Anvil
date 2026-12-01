package declared

import (
	"encoding/json"
	"testing"
)

func TestNestedValidationLocations(t *testing.T) {
	tests := []struct {
		name     string
		fixture  string
		mutate   func(*Declaration)
		location string
	}{
		{"metadata", "tm_test_tagged.json", func(d *Declaration) { d.Metadata.IconURL = stringPointer("http://invalid") }, "metadata.iconURL"},
		{"op return member", "tm_test_tagged.json", func(d *Declaration) { d.Admission.Rules[0].Script.OpReturn.Trailing = "bogus" }, "admission.rules[0].script.op_return.trailing"},
		{"template part", "tm_test_template.json", func(d *Declaration) { d.Admission.Rules[0].Script.Template.Parts[1].Encoding = "bogus" }, "admission.rules[0].script.template.parts[1].encoding"},
		{"satoshis", "tm_test_tagged.json", func(d *Declaration) {
			minimum, maximum := uint64(2), uint64(1)
			d.Admission.Rules[0].Satoshis = &Satoshis{Min: &minimum, Max: &maximum}
		}, "admission.rules[0].satoshis.min"},
		{"typed record field", "tm_test_tagged.json", func(d *Declaration) {
			capture := &d.Admission.Rules[0].Captures[0].Capture
			capture.Type = "typed_record"
			capture.Fields = []TypedRecordField{{Name: "value", Type: "bogus"}}
		}, "admission.rules[0].captures[0].fields[0].type"},
		{"capture source", "tm_test_tagged.json", func(d *Declaration) { *d.Admission.Rules[0].Captures[0].Capture.From.Field = maxFields }, "admission.rules[0].captures[0].from.field"},
		{"capture default conversion", "tm_test_tagged.json", func(d *Declaration) {
			bad := "ff"
			capture := &d.Admission.Rules[0].Captures[0].Capture
			capture.Optional = true
			capture.Default = &TypedLiteral{Hex: &bad}
		}, "admission.rules[0].captures[0].default.hex"},
		{"json path element", "tm_test_tagged.json", func(d *Declaration) {
			d.Admission.Rules[0].Captures[0].Capture.Type = "json"
			index := -1
			path := JSONPath{{Index: &index}}
			name := "tag"
			d.Admission.Rules[0].Captures = append(d.Admission.Rules[0].Captures, NamedCapture{Name: "nested", Capture: Capture{From: CaptureSource{Capture: &name, JSONPath: &path}, Type: "utf8"}})
		}, "admission.rules[0].captures[1].from.json_path[0]"},
		{"delimited member", "tm_test_tagged.json", func(d *Declaration) {
			name := "tag"
			d.Admission.Rules[0].Captures = append(d.Admission.Rules[0].Captures, NamedCapture{Name: "bounded", Capture: Capture{From: CaptureSource{Capture: &name, Delimited: &DelimitedCapture{StartHex: "00", EndHex: "01", MaxScan: 1, Search: "bogus"}}, Type: "bytes"}})
		}, "admission.rules[0].captures[1].from.delimited.search"},
		{"check op", "tm_test_tagged.json", func(d *Declaration) { d.Admission.Rules[0].Checks[0].Op = "bogus" }, "admission.rules[0].checks[0].op"},
		{"check protocol", "tm_test_signed.json", func(d *Declaration) { d.Admission.Rules[0].Checks[0].Protocol.Literal.SecurityLevel = 3 }, "admission.rules[0].checks[0].protocol.literal"},
		{"shape segment", "tm_test_tagged.json", func(d *Declaration) {
			bad := "bogus"
			minimum, maximum := uint64(1), uint64(1)
			d.Admission.Rules[0].Checks[0] = Check{Op: "ascii_shape", A: stringPointer("tag"), Segments: &[]ShapeSegment{{Class: &bad, LenMin: &minimum, LenMax: &maximum}}}
		}, "admission.rules[0].checks[0].segments[0].class"},
		{"admit", "tm_test_tagged.json", func(d *Declaration) { *d.Admission.Rules[0].Admit.Offset = 0 }, "admission.rules[0].admit.offset"},
		{"record element", "tm_test_tagged.json", func(d *Declaration) { d.Lookup.Record[0] = "missing" }, "lookup.record[0]"},
		{"index member", "tm_test_template.json", func(d *Declaration) { d.Lookup.Indexes[0].Mode = "bogus" }, "lookup.indexes[0].mode"},
		{"selector member", "tm_test_template.json", func(d *Declaration) { d.Lookup.Selectors[0].Presence = "bogus" }, "lookup.selectors[0].presence"},
		{"ignored field type", "tm_test_tagged.json", func(d *Declaration) {
			d.Lookup.IgnoredFields = []QueryMember{{Field: "ignored", Type: "bogus"}}
		}, "lookup.ignored_fields[0].type"},
		{"list all member", "tm_test_tagged.json", func(d *Declaration) { d.Lookup.ListAll.Mode = "bogus" }, "lookup.list_all.mode"},
		{"paging member", "tm_test_tagged.json", func(d *Declaration) {
			d.Lookup.Paging = &Paging{LimitField: "limit", OffsetField: "offset", Default: 1, Max: 2, Coerce: "bogus"}
		}, "lookup.paging.coerce"},
		{"hide expired member", "tm_test_tagged.json", func(d *Declaration) { d.Lookup.HideExpired = &HideExpired{Capture: "tag", Unit: "unix_seconds"} }, "lookup.hide_expired.capture"},
		{"exclusive element", "tm_test_tagged.json", func(d *Declaration) { d.Lookup.Exclusive = [][]string{{"missing", "list"}} }, "lookup.exclusive[0][0]"},
		{"order member", "tm_test_tagged.json", func(d *Declaration) { d.Lookup.Order.Tie = "bogus" }, "lookup.order.tie"},
		{"legacy field", "tm_test_tagged.json", func(d *Declaration) { *d.Lookup.Legacy.Fields[0].Capture = "missing" }, "lookup.legacy.fields[0].capture"},
		{"legacy literal", "tm_test_tagged.json", func(d *Declaration) {
			bad := "GG"
			field := &d.Lookup.Legacy.Fields[0]
			field.Capture = nil
			field.Literal = &TypedLiteral{Hex: &bad}
		}, "lookup.legacy.fields[0].literal.hex"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			declaration := fixtureDeclaration(t, test.fixture)
			test.mutate(declaration)
			data, err := json.Marshal(declaration)
			if err != nil {
				t.Fatal(err)
			}
			_, err = Parse(data)
			if err == nil {
				t.Fatal("Parse succeeded, want refusal")
			}
			typed, ok := err.(*Error)
			if !ok || typed.Location != test.location {
				t.Fatalf("location = %q, want %q (error %v)", typed.Location, test.location, err)
			}
		})
	}
}
