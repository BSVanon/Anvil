package declared

import (
	"encoding/json"
	"reflect"
	"testing"
)

// decoderMatches reports whether encoding/json stores a body member named key
// into a struct field tagged with declared.
func decoderMatches(t *testing.T, declared, key string) bool {
	t.Helper()
	typ := reflect.StructOf([]reflect.StructField{{
		Name: "Field", Type: reflect.TypeOf(""), Tag: reflect.StructTag(`json:"` + declared + `"`),
	}})
	body, err := json.Marshal(map[string]string{key: "set"})
	if err != nil {
		t.Fatal(err)
	}
	value := reflect.New(typ)
	if err := json.Unmarshal(body, value.Interface()); err != nil {
		t.Fatal(err)
	}
	return value.Elem().Field(0).String() == "set"
}

func TestJSONFoldMatchesTheDecoder(t *testing.T) {
	pairs := []struct {
		declared, key string
		match         bool
	}{
		{"limit", "limit", true},
		{"limit", "LIMIT", true},
		{"limit", "Limit", true},
		{"kind", "Kind", true},     // Kelvin sign folds like K
		{"KIND", "KIND", true},     // and like k
		{"status", "ſtatus", true}, // long s folds like s
		{"σ", "ς", true},           // sigma and final sigma share an orbit
		{"Σ", "σ", true},
		{"straße", "STRAẞE", true}, // sharp s and capital sharp s
		{"limit", "limits", false},
		{"id", "ıd", false}, // dotless i has no fold orbit with i
		{"id", "İd", false}, // nor does dotted capital I
		{"a", "b", false},
	}
	for _, pair := range pairs {
		decoder := decoderMatches(t, pair.declared, pair.key)
		folded := jsonFold(pair.declared) == jsonFold(pair.key)
		if decoder != pair.match || folded != pair.match {
			t.Errorf("%q vs %q: decoder=%v fold=%v want %v", pair.declared, pair.key, decoder, folded, pair.match)
		}
	}
}

func TestJSONFoldInvalidBytes(t *testing.T) {
	// The decoder unquotes a member name with each invalid byte as U+FFFD.
	var decoded map[string]any
	if err := json.Unmarshal([]byte("{\"a\xffb\":1}"), &decoded); err != nil {
		t.Fatal(err)
	}
	if _, ok := decoded["a�b"]; !ok {
		t.Fatalf("decoded keys %v", decoded)
	}
	if got := jsonFold("a\xff\xfeb"); got != "A��B" {
		t.Fatalf("jsonFold invalid bytes = %q", got)
	}
	if jsonFold("a\xffb") != jsonFold("A�B") {
		t.Fatal("invalid byte does not fold like U+FFFD")
	}
}

func TestQueryMembersHas(t *testing.T) {
	members := queryMembers{}
	if err := members.add("kind", "string"); err != nil {
		t.Fatal(err)
	}
	if !members.has("kind") || members.has("KIND") || members.has("Kind") || members.has("other") {
		t.Fatal("has must report only the exact declared name")
	}
	if err := members.add("KIND", "integer"); err == nil {
		t.Fatal("a name that folds onto a declared name must be refused")
	}
}

func TestMemberMatchModes(t *testing.T) {
	tests := []struct {
		name, member, declared string
		exact, folded          bool
	}{
		{"ASCII case", "OWNER", "owner", false, true},
		{"Kelvin sign", "Kind", "kind", false, true},
		{"long s", "ſtatus", "status", false, true},
		{"exact equality", "owner", "owner", true, true},
		{"invalid UTF-8", "A\xffB", "a�b", false, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := MemberMatchExact.Matches(test.member, test.declared); got != test.exact {
				t.Fatalf("exact=%v, want %v", got, test.exact)
			}
			if got := MemberMatchCaseFold.Matches(test.member, test.declared); got != test.folded {
				t.Fatalf("case_fold=%v, want %v", got, test.folded)
			}
		})
	}
}

func TestMemberMatchParsing(t *testing.T) {
	declaration, err := parseMemberEdit(t, nil)
	if err != nil || declaration.MemberMatch != MemberMatchExact {
		t.Fatalf("absent member_match: declaration=%#v err=%v", declaration, err)
	}
	for _, bad := range []any{"fold", "", nil, true} {
		_, err := parseMemberEdit(t, func(root map[string]any) { root["member_match"] = bad })
		if err == nil || errorCode(err) != CodeInvalid {
			t.Fatalf("member_match=%#v error=%v, want invalid", bad, err)
		}
	}
}
