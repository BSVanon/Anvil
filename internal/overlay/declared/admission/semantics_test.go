package admission

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	crypto "github.com/bsv-blockchain/go-sdk/primitives/hash"
)

func TestOpReturnPushGrammar(t *testing.T) {
	truth := true
	falsehood := false
	tests := []struct {
		name   string
		script []byte
		form   declared.OpReturnScript
		fields [][]byte
		ok     bool
	}{
		{"safe_direct", []byte{0, 0x6a, 1, 'a'}, opReturnForm(&truth, 1, 1, "", ""), [][]byte{{'a'}}, true},
		{"bare_allowed", []byte{0x6a, 0}, opReturnForm(&falsehood, 1, 1, "", ""), [][]byte{{}}, true},
		{"bare_refused", []byte{0x6a, 0}, opReturnForm(&truth, 1, 1, "", ""), nil, false},
		{"pushdata_one", []byte{0, 0x6a, 0x4c, 1, 'a'}, opReturnForm(&truth, 1, 1, "", ""), [][]byte{{'a'}}, true},
		{"pushdata_two", []byte{0, 0x6a, 0x4d, 1, 0, 'a'}, opReturnForm(&truth, 1, 1, "", ""), [][]byte{{'a'}}, true},
		{"pushdata_four_refused", []byte{0, 0x6a, 0x4e, 0, 0, 0, 0}, opReturnForm(&truth, 0, 1, "", ""), nil, false},
		{"stop_at_nonpush", []byte{0, 0x6a, 1, 'a', 0x51}, opReturnForm(&truth, 1, 1, "stop_at_nonpush", ""), [][]byte{{'a'}}, true},
		{"nonpush_refused", []byte{0, 0x6a, 1, 'a', 0x51}, opReturnForm(&truth, 1, 1, "", ""), nil, false},
		{"extra_ignored_without_parse", []byte{0, 0x6a, 1, 'a', 0x4d}, opReturnForm(&truth, 1, 1, "", "ignore"), [][]byte{{'a'}}, true},
		{"truncated", []byte{0, 0x6a, 0x4c}, opReturnForm(&truth, 0, 1, "", ""), nil, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			match, ok := matchOpReturn(test.script, test.form)
			if ok != test.ok || ok && !equalByteSlices(match.fields, test.fields) {
				t.Fatalf("match = %x, %v; want %x, %v", match.fields, ok, test.fields, test.ok)
			}
		})
	}
}

func TestTemplatePushAndNestedGrammar(t *testing.T) {
	slot := "value"
	length := uint64(1)
	minimal := declared.TemplateScript{Parts: []declared.TemplatePart{{Push: &slot, Len: &length}}}
	if _, ok := matchTemplate([]byte{1, 'a'}, minimal, false); !ok {
		t.Fatal("minimal direct push did not match")
	}
	if _, ok := matchTemplate([]byte{0x4c, 1, 'a'}, minimal, false); ok {
		t.Fatal("nonminimal push matched minimal template")
	}
	anyEncoding := "any"
	minimal.Parts[0].Encoding = anyEncoding
	if slots, ok := matchTemplate([]byte{0x4c, 1, 'a'}, minimal, false); !ok || string(slots[slot]) != "a" {
		t.Fatalf("any push = %v, %v", slots, ok)
	}
	maximum := uint64(3)
	nested := declared.TemplateScript{Parts: []declared.TemplatePart{{VarintPush: &slot, LenMax: &maximum}}}
	if slots, ok := matchTemplate([]byte{0xfd, 1, 0, 'x'}, nested, true); !ok || string(slots[slot]) != "x" {
		t.Fatalf("nonminimal varint = %v, %v", slots, ok)
	}
	if _, ok := matchTemplate([]byte{0xfe, 1, 0, 0, 0, 'x'}, nested, true); ok {
		t.Fatal("0xfe nested varint matched")
	}
}

func TestDelimitedAlignmentAndJSONMemberRules(t *testing.T) {
	form := declared.DelimitedCapture{StartHex: "12", EndHex: "34", MaxScan: 16, Search: "hex_text"}
	value, ok := delimit([]byte{0x01, 0x23, 0x40}, form)
	if !ok || !slices.Equal(value, []byte{0x12, 0x34}) {
		t.Fatalf("odd-aligned delimiter = %x, %v", value, ok)
	}
	key := "outer"
	leaf := "leaf"
	path := declared.JSONPath{{Key: &key}, {Key: &leaf}}
	raw := []byte(`{"outer":{"leaf":"first"},"OUTER":{"leaf":null},"outer":{"leaf":"last"}}`)
	value, present, malformed, _ := selectJSONPath(raw, path, "utf8", true, declared.MemberMatchCaseFold)
	if malformed || !present || string(value) != "last" {
		t.Fatalf("merged path = %q, %v, %v", value, present, malformed)
	}
	wrong := []byte(`{"outer":7,"outer":{"leaf":"last"}}`)
	if _, _, malformed, _ := selectJSONPath(wrong, path, "utf8", true, declared.MemberMatchExact); !malformed {
		t.Fatal("wrong intermediate kind was not malformed")
	}
	numericKey := "n"
	numericPath := declared.JSONPath{{Key: &numericKey}}
	value, present, malformed, numeric := selectJSONPath([]byte(`{"n":"\u0001"}`), numericPath, "uint_le", false, declared.MemberMatchExact)
	if malformed || !present || numeric || !slices.Equal(value, []byte{1}) {
		t.Fatalf("byte numeric source = %x, %v, %v, %v", value, present, malformed, numeric)
	}
	value, present, malformed, numeric = selectJSONPath([]byte(`{"n":513}`), numericPath, "uint_le", false, declared.MemberMatchExact)
	if malformed || !present || !numeric || string(value) != "513" {
		t.Fatalf("JSON numeric source = %q, %v, %v, %v", value, present, malformed, numeric)
	}
	if _, _, malformed, _ := selectJSONPath([]byte(`{"n":7}`), numericPath, "utf8", false, declared.MemberMatchExact); !malformed {
		t.Fatal("JSON number supplied a textual capture")
	}
	value, present, malformed, numeric = selectJSONPath([]byte(`{"n":7,"n":null}`), numericPath, "int", false, declared.MemberMatchExact)
	if malformed || !present || !numeric || string(value) != "7" {
		t.Fatalf("null numeric leaf = %q, %v, %v, %v", value, present, malformed, numeric)
	}
}

func TestEveryNonCryptoCheck(t *testing.T) {
	rule := declared.Rule{Captures: declared.CaptureSet{
		{Name: "number", Capture: declared.Capture{Type: "int"}},
		{Name: "text", Capture: declared.Capture{Type: "utf8"}},
		{Name: "key", Capture: declared.Capture{Type: "bytes"}},
		{Name: "digest", Capture: declared.Capture{Type: "bytes"}},
		{Name: "optional_a", Capture: declared.Capture{Type: "bytes", Optional: true}},
		{Name: "optional_b", Capture: declared.Capture{Type: "bytes", Optional: true}},
	}}
	key := make([]byte, 33)
	digest := crypto.Hash160(key)
	captures, err := declared.BuildCaptures(rule, []declared.CaptureInput{
		{Present: true, Raw: []byte("7")},
		{Present: true, Raw: []byte("AB12")},
		{Present: true, Raw: key},
		{Present: true, Raw: digest},
		{Present: true, Raw: []byte{1}},
		{},
	})
	if err != nil {
		t.Fatal(err)
	}
	number, text, keyName, digestName := "number", "text", "key", "digest"
	optionalA, optionalB := "optional_a", "optional_b"
	seven, six, eight := json.Number("7"), json.Number("6"), json.Number("8")
	values := []declared.Scalar{{Number: &six}, {Number: &seven}}
	present := []string{optionalA}
	exactly := []string{optionalA, optionalB}
	class := "upper_alnum"
	minimum, maximum := uint64(4), uint64(4)
	rule.Checks = []declared.Check{
		{Op: "eq", A: &number, Num: &seven},
		{Op: "in", A: &number, Values: &values},
		{Op: "range", A: &number, Min: &six, Max: &eight},
		{Op: "len", A: &text, Min: &minimumNumber, Max: &maximumNumber},
		{Op: "present", Of: &present},
		{Op: "exactly_one_present", Of: &exactly},
		{Op: "hash160_eq", A: &keyName, B: &digestName},
		{Op: "ascii_shape", A: &text, Class: &class, LenMin: &minimum, LenMax: &maximum},
	}
	evaluation := evaluation{ctx: context.Background()}
	if ok, err := evaluation.runChecks(rule, scriptMatch{}, captures); err != nil || !ok {
		t.Fatalf("checks = %v, %v", ok, err)
	}
}

var (
	minimumNumber = json.Number("4")
	maximumNumber = json.Number("4")
)

func TestDeclarationOrderWinnerAndFirstMatch(t *testing.T) {
	ruleA := taggedRule("a", -2)
	ruleB := taggedRule("b", -1)
	declaration := minimalDeclaration(ruleA)
	declaration.Admission.Rules = []declared.Rule{ruleA, ruleB}
	tx := transactionWithScripts([]byte{0x51}, safeReturn("b"), safeReturn("a"))
	manager := NewTopicManager(declaration)
	captures, ok, err := manager.Extract(context.Background(), tx, 0)
	if err != nil || !ok {
		t.Fatalf("all_outputs extract = %v, %v", ok, err)
	}
	value, present := captures.Get("tag")
	if !present || value.Text != "a" {
		t.Fatalf("all_outputs winner = %#v, %v", value, present)
	}
	declaration.Admission.Scan = "first_match"
	manager = NewTopicManager(declaration)
	captures, ok, err = manager.Extract(context.Background(), tx, 0)
	if err != nil || !ok {
		t.Fatalf("first_match extract = %v, %v", ok, err)
	}
	value, present = captures.Get("tag")
	if !present || value.Text != "b" {
		t.Fatalf("first_match winner = %#v, %v", value, present)
	}
}

func TestCaptureSourcesAndOperators(t *testing.T) {
	safe := true
	fieldZero, fieldOne, fieldTwo := 0, 1, 2
	rangeValue := []int{1, 3}
	pathKey := "x"
	path := declared.JSONPath{{Key: &pathKey}}
	baseName := "base"
	jsonName := "json_source"
	nestedBaseName := "nested_base"
	stringLiteral := "L"
	maximum := uint64(1)
	nestedSlot := "nested_value"
	marker := declared.DelimitedCapture{StartHex: "62", EndHex: "63", MaxScan: 4, Search: "bytes"}
	amount := uint64(513)
	rule := declared.Rule{
		Name:     "sources",
		Script:   declared.Script{OpReturn: &declared.OpReturnScript{Safe: &safe, FieldsMin: 3, FieldsMax: 3}},
		Satoshis: &declared.Satoshis{Eq: &amount},
		Captures: declared.CaptureSet{
			{Name: baseName, Capture: declared.Capture{From: declared.CaptureSource{Field: &fieldZero}, Type: "bytes"}},
			{Name: "range", Capture: declared.Capture{From: declared.CaptureSource{Capture: &baseName, Range: &rangeValue}, Type: "bytes"}},
			{Name: jsonName, Capture: declared.Capture{From: declared.CaptureSource{Field: &fieldOne}, Type: "json_any"}},
			{Name: "selected", Capture: declared.Capture{From: declared.CaptureSource{Capture: &jsonName, JSONPath: &path}, Type: "utf8"}},
			{Name: "script", Capture: declared.Capture{From: declared.CaptureSource{Script: &safe}, Type: "bytes"}},
			{Name: "amount", Capture: declared.Capture{From: declared.CaptureSource{Satoshis: &safe}, Type: "uint_le"}},
			{Name: "target", Capture: declared.Capture{From: declared.CaptureSource{AdmitIndex: &safe}, Type: "uint_string", LeadingZeros: "refuse"}},
			{Name: "literal", Capture: declared.Capture{From: declared.CaptureSource{Literal: &declared.Scalar{String: &stringLiteral}}, Type: "utf8"}},
			{Name: "delimited", Capture: declared.Capture{From: declared.CaptureSource{Capture: &baseName, Delimited: &marker}, Type: "bytes"}},
			{Name: nestedBaseName, Capture: declared.Capture{From: declared.CaptureSource{Field: &fieldTwo}, Type: "bytes"}},
			{Name: nestedSlot, Capture: declared.Capture{From: declared.CaptureSource{Capture: &nestedBaseName, NestedTemplate: &declared.TemplateScript{
				Parts: []declared.TemplatePart{{VarintPush: &nestedSlot, LenMax: &maximum}},
			}}, Type: "bytes"}},
		},
		Admit: declared.Admit{Output: "self"},
	}
	jsonField := []byte(`{"x":"Y"}`)
	scriptBytes := []byte{0, 0x6a, 4, 'a', 'b', 'c', 'd', byte(len(jsonField))}
	scriptBytes = append(scriptBytes, jsonField...)
	scriptBytes = append(scriptBytes, 2, 1, 'z')
	tx := transactionWithScripts(scriptBytes)
	tx.Outputs[0].Satoshis = amount
	captures, ok, err := NewTopicManager(minimalDeclaration(rule)).Extract(context.Background(), tx, 0)
	if err != nil || !ok {
		t.Fatalf("Extract = %v, %v", ok, err)
	}
	assertCaptureBytes(t, captures, "range", []byte("bc"))
	assertCaptureText(t, captures, "selected", "Y")
	assertCaptureBytes(t, captures, "script", scriptBytes)
	assertCaptureText(t, captures, "literal", "L")
	assertCaptureBytes(t, captures, "delimited", []byte("bc"))
	assertCaptureBytes(t, captures, nestedSlot, []byte("z"))
	amountValue, present := captures.Get("amount")
	if !present || amountValue.Uint == nil || *amountValue.Uint != amount {
		t.Fatalf("amount = %#v, %v", amountValue, present)
	}
	targetValue, present := captures.Get("target")
	if !present || targetValue.Uint == nil || *targetValue.Uint != 0 {
		t.Fatalf("target = %#v, %v", targetValue, present)
	}

	length := uint64(1)
	slot := "slot"
	slotRule := declared.Rule{
		Name:     "slot",
		Script:   declared.Script{Template: &declared.TemplateScript{Parts: []declared.TemplatePart{{Push: &slot, Len: &length}}}},
		Captures: declared.CaptureSet{{Name: slot, Capture: declared.Capture{From: declared.CaptureSource{Slot: &slot}, Type: "bytes"}}},
		Admit:    declared.Admit{Output: "self"},
	}
	slotCaptures, ok, err := NewTopicManager(minimalDeclaration(slotRule)).Extract(context.Background(), transactionWithScripts([]byte{1, 'q'}), 0)
	if err != nil || !ok {
		t.Fatalf("slot Extract = %v, %v", ok, err)
	}
	assertCaptureBytes(t, slotCaptures, slot, []byte("q"))

	pushdropTx, _ := signedTransactions(t)
	locking := true
	keyRule := declared.Rule{
		Name:   "locking_key",
		Script: declared.Script{PushDrop: &declared.FieldScript{FieldsMin: 3, FieldsMax: 3}},
		Captures: declared.CaptureSet{{Name: "locking_key", Capture: declared.Capture{
			From: declared.CaptureSource{LockingKey: &locking}, Type: "pubkey",
		}}},
		Admit: declared.Admit{Output: "self"},
	}
	keyCaptures, ok, err := NewTopicManager(minimalDeclaration(keyRule)).Extract(context.Background(), pushdropTx, 0)
	if err != nil || !ok {
		t.Fatalf("locking key Extract = %v, %v", ok, err)
	}
	keyValue, present := keyCaptures.Get("locking_key")
	if !present || len(keyValue.Bytes) != 33 {
		t.Fatalf("locking key = %#v, %v", keyValue, present)
	}
}

func assertCaptureBytes(t *testing.T, captures declared.Captures, name string, want []byte) {
	t.Helper()
	value, present := captures.Get(name)
	if !present || !slices.Equal(value.Bytes, want) {
		t.Fatalf("capture %s = %x, %v; want %x", name, value.Bytes, present, want)
	}
}

func assertCaptureText(t *testing.T, captures declared.Captures, name, want string) {
	t.Helper()
	value, present := captures.Get(name)
	if !present || value.Text != want {
		t.Fatalf("capture %s = %q, %v; want %q", name, value.Text, present, want)
	}
}

func taggedRule(tag string, offset int) declared.Rule {
	safe := true
	field := 0
	name := "tag"
	return declared.Rule{
		Name:   "tagged",
		Script: declared.Script{OpReturn: &declared.OpReturnScript{Safe: &safe, FieldsMin: 1, FieldsMax: 1}},
		Captures: declared.CaptureSet{{Name: name, Capture: declared.Capture{
			From: declared.CaptureSource{Field: &field}, Type: "utf8",
		}}},
		Checks: []declared.Check{{Op: "eq", A: &name, Str: &tag}},
		Admit:  declared.Admit{Output: "offset", Offset: &offset, TargetNotOpReturn: &safe},
	}
}

func safeReturn(value string) []byte {
	return append([]byte{0, 0x6a, byte(len(value))}, []byte(value)...)
}

func opReturnForm(safe *bool, minimum, maximum int, trailing, extra string) declared.OpReturnScript {
	return declared.OpReturnScript{Safe: safe, FieldsMin: minimum, FieldsMax: maximum, Trailing: trailing, ExtraFields: extra}
}

func equalByteSlices(left, right [][]byte) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if !slices.Equal(left[i], right[i]) {
			return false
		}
	}
	return true
}
