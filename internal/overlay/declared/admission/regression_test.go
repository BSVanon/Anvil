package admission

import (
	"context"
	"encoding/hex"
	"slices"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
)

func TestOP1NegateIsNeverAPush(t *testing.T) {
	slot := "value"
	length := uint64(1)
	any := "any"
	template := declared.TemplateScript{Parts: []declared.TemplatePart{{Push: &slot, Len: &length, Encoding: any}}}
	if _, ok := matchTemplate([]byte{0x4f}, template, false); ok {
		t.Fatal("OP_1NEGATE matched an encoding:any template push")
	}
	template.Parts[0].Encoding = ""
	if _, ok := matchTemplate([]byte{0x4f}, template, false); ok {
		t.Fatal("OP_1NEGATE matched a minimal template push")
	}
	if slots, ok := matchTemplate([]byte{1, 0x81}, template, false); !ok || !slices.Equal(slots[slot], []byte{0x81}) {
		t.Fatalf("direct 0x81 push = %x, %v", slots[slot], ok)
	}

	rule := declared.Rule{
		Name:   "not_negate",
		Script: declared.Script{Template: &declared.TemplateScript{Parts: []declared.TemplatePart{{Push: &slot, Len: &length, Encoding: any}}}},
		Captures: declared.CaptureSet{{Name: slot, Capture: declared.Capture{
			From: declared.CaptureSource{Slot: &slot}, Type: "bytes",
		}}},
		Admit: declared.Admit{Output: "self"},
	}
	if _, admitted, err := NewTopicManager(minimalDeclaration(rule)).Extract(context.Background(), transactionWithScripts([]byte{0x4f}), 0); err != nil || admitted {
		t.Fatalf("review vector admitted = %v, err = %v", admitted, err)
	}

	publicKey, err := hex.DecodeString("0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798")
	if err != nil {
		t.Fatal(err)
	}
	pushDropScript := append([]byte{0x21}, publicKey...)
	pushDropScript = append(pushDropScript, 0xac, 0x4f, 0x75)
	if _, ok := matchPushDrop(pushDropScript, declared.FieldScript{FieldsMin: 1, FieldsMax: 1}); ok {
		t.Fatal("PushDrop admitted OP_1NEGATE as a field")
	}

	safe := true
	if _, ok := matchOpReturn([]byte{0, 0x6a, 0x4f}, opReturnForm(&safe, 1, 1, "", "")); ok {
		t.Fatal("OP_RETURN admitted OP_1NEGATE as a field")
	}
}

func TestByteOperatorsUseRetainedSourceBytes(t *testing.T) {
	tests := []struct {
		name      string
		typ       string
		normalize string
		source    []byte
		rangeAt   []int
		wantHex   string
	}{
		{name: "normalized_utf8", typ: "utf8", normalize: "ascii_lower", source: []byte("ABC"), rangeAt: []int{0, 1}, wantHex: "41"},
		{name: "canonical_json", typ: "json", source: []byte(`{"b":1,"a":2}`), rangeAt: []int{2, 3}, wantHex: "62"},
		{name: "numeric_from_bytes", typ: "uint_le", source: []byte{1, 2}, rangeAt: []int{0, 1}, wantHex: "01"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			safe := true
			field := 0
			base, sliced := "base", "sliced"
			rule := declared.Rule{
				Name:   "retained_bytes",
				Script: declared.Script{OpReturn: &declared.OpReturnScript{Safe: &safe, FieldsMin: 1, FieldsMax: 1}},
				Captures: declared.CaptureSet{
					{Name: base, Capture: declared.Capture{From: declared.CaptureSource{Field: &field}, Type: test.typ, Normalize: test.normalize}},
					{Name: sliced, Capture: declared.Capture{From: declared.CaptureSource{Capture: &base, Range: &test.rangeAt}, Type: "bytes"}},
				},
				Checks: []declared.Check{{Op: "eq", A: &sliced, Hex: &test.wantHex}},
				Admit:  declared.Admit{Output: "self"},
			}
			script := append([]byte{0, 0x6a, byte(len(test.source))}, test.source...)
			captures, admitted, err := NewTopicManager(minimalDeclaration(rule)).Extract(context.Background(), transactionWithScripts(script), 0)
			if err != nil || !admitted {
				t.Fatalf("Extract = %v, %v", admitted, err)
			}
			want, err := hex.DecodeString(test.wantHex)
			if err != nil {
				t.Fatal(err)
			}
			assertCaptureBytes(t, captures, sliced, want)
		})
	}
}

func TestWinnerTargetsRemainInVoutOrder(t *testing.T) {
	rule := taggedRule("a", -1)
	tx := transactionWithScripts([]byte{0x51}, safeReturn("a"), []byte{0x51}, safeReturn("a"))
	matches, err := NewTopicManager(minimalDeclaration(rule)).evaluate(context.Background(), tx)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := matchTargets(matches), []uint32{0, 2}; !slices.Equal(got, want) {
		t.Fatalf("targets = %v, want %v", got, want)
	}
}
