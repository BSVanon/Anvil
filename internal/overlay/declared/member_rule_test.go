package declared

import (
	"encoding/json"
	"strings"
	"testing"
)

// memberBase is a neutral declaration that uses the member-rule, admission and
// order knobs. Tests edit a decoded copy and parse the result; re-encoding sorts
// object members, so capture names sort in dependency order.
const memberBase = `{
  "anvil_topic": 1, "manager": "tm_test_members", "service": "ls_test_members", "version": "1.0.0",
  "documentation": "Neutral member records.",
  "metadata": {"name": "Member test records", "shortDescription": "Neutral member records"},
  "admission": {"scan": "all_outputs", "spent_inputs": "remove", "rules": [{
    "name": "record",
    "script": {"op_return": {"safe": true, "fields_min": 3, "fields_max": 3}},
    "captures": {
      "body": {"from": {"field": 0}, "type": "typed_record", "fields": [
        {"name": "owner", "type": "string"}, {"name": "count", "type": "number"},
        {"name": "detail", "type": "raw"}]},
      "body_count": {"from": {"capture": "body", "json_path": ["count"]}, "type": "uint_string",
        "optional": true, "leading_zeros": "refuse"},
      "body_owner": {"from": {"capture": "body", "json_path": ["owner"]}, "type": "utf8", "optional": true},
      "key": {"from": {"field": 1}, "type": "bytes", "len": 33},
      "key_hash": {"from": {"field": 2}, "type": "bytes", "len": 20},
      "key_text": {"from": {"capture": "key", "delimited": {"start_hex": "7b22", "end_hex": "227d",
        "max_scan": 64, "search": "hex_text"}}, "type": "bytes", "optional": true}
    },
    "checks": [{"op": "hash160_eq", "a": "key", "b": "key_hash"}],
    "admit": {"output": "offset", "offset": -1, "target_spendable": true}
  }]},
  "lookup": {
    "record": ["body_owner", "body_count", "key_text"],
    "indexes": [{"name": "by_owner", "capture": "body_owner", "mode": "exact"},
      {"name": "by_count", "capture": "body_count", "mode": "exact"}],
    "selectors": [{"field": "owner", "type": "string", "index": "by_owner", "match": "unicode_equal_fold",
      "presence": "nonempty"}],
    "combine": "and", "require_selector": false, "unknown_fields": "ignore",
    "ignored_fields": [{"field": "list", "type": "string"}],
    "exclusive": [],
    "order": {"mode": "primary_key"},
    "paging": {"limit_field": "limit", "offset_field": "offset", "default": 10, "max": 50, "coerce": "clamp"},
    "legacy": {"metadata": "omit"}
  }
}`

type memberEdit struct {
	name    string
	edit    func(map[string]any)
	wantErr string // empty: the edited declaration parses
}

func parseMemberEdit(t *testing.T, edit func(map[string]any)) (*Declaration, error) {
	t.Helper()
	var d map[string]any
	if err := json.Unmarshal([]byte(memberBase), &d); err != nil {
		t.Fatal(err)
	}
	if edit != nil {
		edit(d)
	}
	data, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	return Parse(data)
}

func runMemberEdits(t *testing.T, edits []memberEdit) {
	t.Helper()
	for _, test := range edits {
		t.Run(test.name, func(t *testing.T) {
			_, err := parseMemberEdit(t, test.edit)
			switch {
			case test.wantErr == "" && err != nil:
				t.Fatalf("parse: %v", err)
			case test.wantErr != "" && (err == nil || !strings.Contains(err.Error(), test.wantErr)):
				t.Fatalf("error=%v, want one containing %q", err, test.wantErr)
			}
		})
	}
}

// at walks decoded JSON by object keys and array indexes.
func at(value any, path ...any) any {
	for _, step := range path {
		switch key := step.(type) {
		case string:
			value = value.(map[string]any)[key]
		case int:
			value = value.([]any)[key]
		}
	}
	return value
}

func memberRule(d map[string]any) map[string]any {
	return at(d, "admission", "rules", 0).(map[string]any)
}

func memberCaptures(d map[string]any) map[string]any {
	return memberRule(d)["captures"].(map[string]any)
}

func memberLookup(d map[string]any) map[string]any {
	return d["lookup"].(map[string]any)
}

func typedFields(names ...string) []any {
	fields := make([]any, len(names))
	for i, name := range names {
		fields[i] = map[string]any{"name": name, "type": "string"}
	}
	return fields
}

func ignored(names ...string) func(map[string]any) {
	return func(d map[string]any) {
		members := make([]any, len(names))
		for i, name := range names {
			members[i] = map[string]any{"field": name, "type": "string"}
		}
		memberLookup(d)["ignored_fields"] = members
	}
}

func TestMemberRuleBaseParses(t *testing.T) {
	declaration, err := parseMemberEdit(t, nil)
	if err != nil {
		t.Fatalf("base: %v", err)
	}
	if got := declaration.Lookup.Selectors[0].Type; got != "string" {
		t.Fatalf("selector type=%q", got)
	}
}

func TestQueryMembersAreDistinctUnderFolding(t *testing.T) {
	runMemberEdits(t, []memberEdit{
		{"distinct names", ignored("list", "lists"), ""},
		{"exact duplicate", ignored("list", "list"), "is duplicated"},
		{"ascii case", ignored("list", "LIST"), "under case folding"},
		{"long s", ignored("list", "liſt"), "under case folding"},
		{"kelvin sign", ignored("mark", "marK"), "under case folding"},
		{"selector and ignored field", ignored("OWNER"), "under case folding"},
		{"selector and paging field", func(d map[string]any) {
			at(memberLookup(d), "paging").(map[string]any)["limit_field"] = "Owner"
		}, "under case folding"},
		{"list_all field", func(d map[string]any) {
			memberLookup(d)["list_all"] = map[string]any{"field": "LIST", "value": "all"}
		}, "under case folding"},
	})
}

func TestTypedRecordFieldsAreDistinctUnderFolding(t *testing.T) {
	setFields := func(names ...string) func(map[string]any) {
		return func(d map[string]any) {
			memberCaptures(d)["body"].(map[string]any)["fields"] = append(typedFields(names...), at(memberCaptures(d), "body", "fields", 1), at(memberCaptures(d), "body", "fields", 2))
		}
	}
	runMemberEdits(t, []memberEdit{
		{"ascii case", setFields("owner", "OWNER"), "under case folding"},
		{"long s", setFields("owner", "status", "ſtatus"), "under case folding"},
		{"kelvin sign", setFields("owner", "kind", "Kind"), "under case folding"},
		{"distinct", setFields("owner", "kind"), ""},
	})
}

func TestTypedRecordNumberField(t *testing.T) {
	setType := func(typ string) func(map[string]any) {
		return func(d map[string]any) {
			at(memberCaptures(d), "body", "fields", 1).(map[string]any)["type"] = typ
		}
	}
	runMemberEdits(t, []memberEdit{
		{"number", setType("number"), ""},
		{"float", setType("float"), "invalid type"},
	})
}

func TestSelectorsDeclareTheirJSONType(t *testing.T) {
	selector := func(edit func(map[string]any)) func(map[string]any) {
		return func(d map[string]any) { edit(at(memberLookup(d), "selectors", 0).(map[string]any)) }
	}
	numeric := func(typ string) func(map[string]any) {
		return func(d map[string]any) {
			lookup := memberLookup(d)
			lookup["selectors"] = append(lookup["selectors"].([]any), map[string]any{
				"field": "count", "type": typ, "index": "by_count",
			})
		}
	}
	runMemberEdits(t, []memberEdit{
		{"missing", selector(func(s map[string]any) { delete(s, "type") }), "query field has invalid type"},
		{"integer for text", selector(func(s map[string]any) { s["type"] = "integer" }), "selector type must be string"},
		{"array for scalar", selector(func(s map[string]any) { s["type"] = "array" }), "selector type must be string"},
		{"integer for numeric", numeric("integer"), ""},
		{"string for numeric", numeric("string"), "selector type must be integer"},
		{"outpoint integer", func(d map[string]any) {
			memberLookup(d)["selectors"] = []any{map[string]any{
				"field": "outpoint", "type": "integer", "outpoint": true, "outpoint_forms": []any{"underscore"},
			}}
		}, "outpoint selector type must be string"},
		{"ignored field bool", func(d map[string]any) {
			memberLookup(d)["ignored_fields"] = []any{map[string]any{"field": "list", "type": "bool"}}
		}, "invalid type"},
		{"ignored field untyped", func(d map[string]any) {
			memberLookup(d)["ignored_fields"] = []any{map[string]any{"field": "list"}}
		}, "invalid type"},
		{"ignored field of each type", func(d map[string]any) {
			members := []any{}
			for i, typ := range []string{"string", "integer", "json", "array"} {
				members = append(members, map[string]any{"field": "ignored_" + string(rune('a'+i)), "type": typ})
			}
			memberLookup(d)["ignored_fields"] = members
		}, ""},
	})
}
