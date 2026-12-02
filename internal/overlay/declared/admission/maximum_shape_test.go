package admission

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

const linearShapeScriptBytes = 192 << 10

func TestMaximumShapeAllocationHasWideFence(t *testing.T) {
	manager, tx := maximumShapeCase(t, maxLockingScriptBytes, 1)
	result := testing.Benchmark(func(b *testing.B) {
		for range b.N {
			if _, err := manager.evaluate(context.Background(), tx); err != nil {
				b.Fatal(err)
			}
		}
	})
	const allocationFence = 48 << 20
	if allocated := result.AllocedBytesPerOp(); allocated > allocationFence {
		t.Fatalf("allocated %d bytes/op, fence is %d", allocated, allocationFence)
	}
	t.Logf("maximum shape: %s, %d bytes/op, %d allocs/op", result.String(), result.AllocedBytesPerOp(), result.AllocsPerOp())
}

func TestMaximumShapeConsumesFormerIgnoredSuffix(t *testing.T) {
	manager, tx := maximumShapeCase(t, maxLockingScriptBytes, 1)
	original := []byte(*tx.Outputs[0].LockingScript)
	formerSuffix := maximumShapeFormerSuffixStart(t)
	if formerSuffix >= len(original) || formerSuffix+(len(original)-formerSuffix)/2 < len(original)-65535 {
		t.Fatalf("former suffix [%d,%d) does not overlap the checked final field as expected", formerSuffix, len(original))
	}
	positions := map[string]int{
		"middle": formerSuffix + (len(original)-formerSuffix)/2,
		"last":   len(original) - 1,
	}
	for name, position := range positions {
		t.Run(name, func(t *testing.T) {
			mutated := bytes.Clone(original)
			mutated[position] = 0xff
			state := evaluation{manager: manager, ctx: context.Background(), tx: transactionWithScripts(mutated)}
			changed := 0
			for rule := range manager.declaration.Admission.Rules {
				_, matched, err := state.matchRule(0, rule)
				if err != nil {
					t.Fatal(err)
				}
				if !matched {
					changed++
				}
			}
			if changed == 0 {
				t.Fatalf("changing script byte %d changed no rule result", position)
			}
		})
	}
}

func TestExtractSnapshotsCallerTransactionBytes(t *testing.T) {
	manager, tx := maximumShapeCase(t, linearShapeScriptBytes, 1)
	lockingScript := []byte(*tx.Outputs[0].LockingScript)
	want := lockingScript[len(lockingScript)-1]
	captures, ok, err := manager.Extract(context.Background(), tx, 0)
	if err != nil || !ok {
		t.Fatalf("Extract ok = %v, err = %v", ok, err)
	}
	lockingScript[len(lockingScript)-1] ^= 0xff
	whole, present := captures.Get("whole_script")
	if !present || whole.Bytes[len(whole.Bytes)-1] != want {
		t.Fatal("capture changed after caller mutated transaction script bytes")
	}
}

func TestMaximumShapeAllocationsGrowLinearlyWithOutputs(t *testing.T) {
	manager, oneOutput := maximumShapeCase(t, linearShapeScriptBytes, 1)
	_, tenOutputs := maximumShapeCase(t, linearShapeScriptBytes, 10)
	one := testing.AllocsPerRun(2, func() {
		if _, err := manager.evaluate(context.Background(), oneOutput); err != nil {
			t.Fatal(err)
		}
	})
	ten := testing.AllocsPerRun(2, func() {
		if _, err := manager.evaluate(context.Background(), tenOutputs); err != nil {
			t.Fatal(err)
		}
	})
	if ten > one*15 {
		t.Fatalf("allocation growth = %.2fx (%0.f -> %0.f), want at most 15x", ten/one, one, ten)
	}
	t.Logf("maximum-shape N:10N allocations = %.0f:%.0f (%.2fx)", one, ten, ten/one)
}

func BenchmarkMaximumShapeAdmission(b *testing.B) {
	manager, tx := maximumShapeCase(b, maxLockingScriptBytes, 1)
	b.ReportAllocs()
	b.SetBytes(maxLockingScriptBytes)
	b.ResetTimer()
	for range b.N {
		if _, err := manager.evaluate(context.Background(), tx); err != nil {
			b.Fatal(err)
		}
	}
}

func maximumShapeCase(tb testing.TB, scriptSize, outputs int) (*TopicManager, *transaction.Transaction) {
	tb.Helper()
	certificateTx, _ := certificateTransactionsTB(tb)
	certificateScript := []byte(*certificateTx.Outputs[0].LockingScript)
	certificateMatch, ok := matchPushDrop(certificateScript, declared.FieldScript{FieldsMin: 2, FieldsMax: 2})
	if !ok {
		tb.Fatal("maximum-shape certificate did not decode")
	}
	outerBytes, outerTemplate, innerTemplate := maximumNestedInput()
	scriptBytes := maximumShapeScript(tb, scriptSize, outerBytes, certificateMatch.fields[0])
	declaration := maximumShapeDeclaration(outerTemplate, innerTemplate)
	assertMaximumDeclarationShape(tb, declaration)
	scripts := make([][]byte, outputs)
	for i := range scripts {
		scripts[i] = scriptBytes
	}
	manager := NewTopicManager(declaration)
	tx := transactionWithScripts(scripts...)
	state := evaluation{manager: manager, ctx: context.Background(), tx: tx}
	for rule := range declaration.Admission.Rules {
		if _, matched, err := state.matchRule(0, rule); err != nil || !matched {
			tb.Fatalf("maximum-shape rule %d matched = %v, err = %v", rule, matched, err)
		}
	}
	return manager, tx
}

func maximumShapeDeclaration(outerTemplate, innerTemplate *declared.TemplateScript) *declared.Declaration {
	safe := true
	fieldJSON, fieldNested, fieldCertificate := 63, 1, 2
	whole, window := "whole_script", "window"
	jsonSource, jsonLeaf := "json_source", "json_leaf"
	nestedSource, nestedMid, nestedValue := "nested_source", "nested_mid", "nested_value"
	certificate := "certificate"
	pathKeys := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
	path := make(declared.JSONPath, len(pathKeys))
	for i := range pathKeys {
		path[i].Key = &pathKeys[i]
	}
	delimited := declared.DelimitedCapture{StartHex: "006a", EndHex: "deadbeef", MaxScan: 65536, Search: "bytes"}
	scriptForm := declared.Script{OpReturn: &declared.OpReturnScript{
		Safe: &safe, FieldsMin: 64, FieldsMax: 64, ExtraFields: "ignore",
	}}
	rules := make([]declared.Rule, 8)
	for i := range rules {
		windowLength, leafLength, nestedLength := json.Number("65536"), uint64(1), json.Number("1")
		class := "alnum"
		present := []string{certificate}
		checks := []declared.Check{
			{Op: "len", A: &window, Min: &windowLength, Max: &windowLength},
			{Op: "ascii_shape", A: &jsonLeaf, Class: &class, LenMin: &leafLength, LenMax: &leafLength},
			{Op: "len", A: &nestedValue, Min: &nestedLength, Max: &nestedLength},
			{Op: "present", Of: &present},
		}
		if i < 4 {
			checks[3] = declared.Check{Op: "brc52_certificate", A: &certificate}
		}
		rules[i] = declared.Rule{
			Name:   fmt.Sprintf("maximum_%d", i),
			Script: scriptForm,
			Captures: declared.CaptureSet{
				{Name: whole, Capture: declared.Capture{From: declared.CaptureSource{Script: &safe}, Type: "bytes"}},
				{Name: window, Capture: declared.Capture{From: declared.CaptureSource{Capture: &whole, Delimited: &delimited}, Type: "bytes"}},
				{Name: jsonSource, Capture: declared.Capture{From: declared.CaptureSource{Field: &fieldJSON}, Type: "bytes"}},
				{Name: jsonLeaf, Capture: declared.Capture{From: declared.CaptureSource{Capture: &jsonSource, JSONPath: &path}, Type: "utf8"}},
				{Name: nestedSource, Capture: declared.Capture{From: declared.CaptureSource{Field: &fieldNested}, Type: "bytes"}},
				{Name: nestedMid, Capture: declared.Capture{From: declared.CaptureSource{Capture: &nestedSource, NestedTemplate: outerTemplate}, Type: "bytes"}},
				{Name: nestedValue, Capture: declared.Capture{From: declared.CaptureSource{Capture: &nestedMid, NestedTemplate: innerTemplate}, Type: "bytes"}},
				{Name: certificate, Capture: declared.Capture{From: declared.CaptureSource{Field: &fieldCertificate}, Type: "certificate"}},
			},
			Checks: checks,
			Admit:  declared.Admit{Output: "self"},
		}
	}
	declaration := minimalDeclaration(rules[0])
	declaration.Admission.Rules = rules
	return declaration
}

func maximumNestedInput() ([]byte, *declared.TemplateScript, *declared.TemplateScript) {
	innerBytes, innerParts := fixedVarintTemplate(32, 32768, "inner", "nested_value", []byte("x"))
	outerBytes, outerParts := fixedVarintTemplate(32, 65535, "outer", "nested_mid", innerBytes)
	return outerBytes, &declared.TemplateScript{Parts: outerParts}, &declared.TemplateScript{Parts: innerParts}
}

func fixedVarintTemplate(parts, total int, prefix, finalName string, final []byte) ([]byte, []declared.TemplatePart) {
	variableParts := parts - 1
	payloadBytes := total - (3 * variableParts) - varintPushSize(len(final))
	base, extra := payloadBytes/variableParts, payloadBytes%variableParts
	encoded := make([]byte, 0, total)
	template := make([]declared.TemplatePart, 0, parts)
	for i := 0; i < variableParts; i++ {
		length := base
		if i < extra {
			length++
		}
		name := fmt.Sprintf("%s_%02d", prefix, i)
		payload := bytes.Repeat([]byte{byte('a' + i%26)}, length)
		encoded = appendVarintPush(encoded, payload)
		declaredLength := uint64(length)
		template = append(template, declared.TemplatePart{VarintPush: &name, Len: &declaredLength})
	}
	encoded = appendVarintPush(encoded, final)
	finalLength := uint64(len(final))
	template = append(template, declared.TemplatePart{VarintPush: &finalName, Len: &finalLength})
	return encoded, template
}

func maximumShapeScript(tb testing.TB, size int, nested, certificate []byte) []byte {
	tb.Helper()
	jsonSource := []byte(`{"a":{"b":{"c":{"d":{"e":{"f":{"g":{"h":"x"}}}}}}}}`)
	jsonSource = append(jsonSource, bytes.Repeat([]byte(" "), (16<<10)-len(jsonSource))...)
	markerField := make([]byte, 65531)
	copy(markerField[len(markerField)-4:], []byte{0xde, 0xad, 0xbe, 0xef})
	const fillerFields = 60
	minimum := 2 + 64*3 + len(markerField) + len(nested) + len(certificate) + len(jsonSource)
	if size < minimum {
		tb.Fatalf("maximum-shape script size %d is too small", size)
	}
	extra := size - minimum
	certificate, extra = padJSONField(certificate, extra)
	jsonSource, extra = padJSONField(jsonSource, extra)
	if extra > fillerFields*65535 {
		tb.Fatalf("maximum-shape script size %d exceeds field capacity", size)
	}
	scriptBytes := []byte{0, 0x6a}
	for _, field := range [][]byte{markerField, nested, certificate} {
		scriptBytes = appendPushData2(scriptBytes, field)
	}
	for range fillerFields {
		length := min(extra, 65535)
		scriptBytes = appendPushData2(scriptBytes, make([]byte, length))
		extra -= length
	}
	scriptBytes = appendPushData2(scriptBytes, jsonSource)
	if len(scriptBytes) != size {
		tb.Fatalf("maximum-shape script length = %d, want %d", len(scriptBytes), size)
	}
	return scriptBytes
}

func padJSONField(field []byte, budget int) ([]byte, int) {
	padding := min(budget, 65535-len(field))
	padded := make([]byte, len(field)+padding)
	copy(padded, field)
	for i := len(field); i < len(padded); i++ {
		padded[i] = ' '
	}
	return padded, budget - padding
}

func maximumShapeFormerSuffixStart(tb testing.TB) int {
	tb.Helper()
	certificateTx, _ := certificateTransactionsTB(tb)
	certificateScript := []byte(*certificateTx.Outputs[0].LockingScript)
	certificateMatch, ok := matchPushDrop(certificateScript, declared.FieldScript{FieldsMin: 2, FieldsMax: 2})
	if !ok {
		tb.Fatal("maximum-shape certificate did not decode")
	}
	nested, _, _ := maximumNestedInput()
	length := 2 + (3 + 65531) + (3 + (16 << 10)) + (3 + len(nested)) + (3 + len(certificateMatch.fields[0]))
	payloadBudget := maxLockingScriptBytes - length - 60*3
	for range 60 {
		payload := min(payloadBudget, 65535)
		length += 3 + payload
		payloadBudget -= payload
	}
	return length
}

func appendPushData2(scriptBytes, payload []byte) []byte {
	var length [2]byte
	binary.LittleEndian.PutUint16(length[:], uint16(len(payload)))
	scriptBytes = append(scriptBytes, 0x4d, length[0], length[1])
	return append(scriptBytes, payload...)
}

func appendVarintPush(encoded, payload []byte) []byte {
	if len(payload) < 0xfd {
		encoded = append(encoded, byte(len(payload)))
	} else {
		var length [2]byte
		binary.LittleEndian.PutUint16(length[:], uint16(len(payload)))
		encoded = append(encoded, 0xfd, length[0], length[1])
	}
	return append(encoded, payload...)
}

func varintPushSize(payload int) int {
	if payload < 0xfd {
		return 1 + payload
	}
	return 3 + payload
}

func assertMaximumDeclarationShape(tb testing.TB, declaration *declared.Declaration) {
	tb.Helper()
	captures, checks, crypto := 0, 0, 0
	for _, rule := range declaration.Admission.Rules {
		captures += len(rule.Captures)
		checks += len(rule.Checks)
		parts := 0
		for _, capture := range rule.Captures {
			if nested := capture.Capture.From.NestedTemplate; nested != nil {
				parts += len(nested.Parts)
			}
		}
		if parts != 64 {
			tb.Fatalf("rule %s template parts = %d, want 64", rule.Name, parts)
		}
		for _, check := range rule.Checks {
			if check.Op == "brc42_signature" || check.Op == "brc52_certificate" {
				crypto++
			}
		}
	}
	if len(declaration.Admission.Rules) != 8 || captures != 64 || checks != 32 || crypto != 4 {
		tb.Fatalf("maximum shape = %d rules, %d captures, %d checks, %d crypto", len(declaration.Admission.Rules), captures, checks, crypto)
	}
}
