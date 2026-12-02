package admission

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
)

func TestLockingScriptRuntimeLimit(t *testing.T) {
	hexPart := "51"
	declaration := minimalDeclaration(declared.Rule{
		Name:   "limit",
		Script: declared.Script{Template: &declared.TemplateScript{Parts: []declared.TemplatePart{{Hex: &hexPart}}, Trailing: "any"}},
		Admit:  declared.Admit{Output: "self"},
	})
	manager := NewTopicManager(declaration)
	tests := []struct {
		name string
		size int
		want bool
	}{
		{"at_limit", maxLockingScriptBytes, true},
		{"one_past", maxLockingScriptBytes + 1, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			scriptBytes := bytes.Repeat([]byte{0x51}, test.size)
			tx := transactionWithScripts(scriptBytes)
			_, got, err := manager.Extract(context.Background(), tx, 0)
			if err != nil || got != test.want {
				t.Fatalf("Extract = %v, %v, want %v", got, err, test.want)
			}
		})
	}
}

func TestCryptoRuntimeLimit(t *testing.T) {
	valid, _ := certificateTransactions(t)
	scriptBytes := []byte(*valid.Outputs[0].LockingScript)
	declaration := loadDeclaration(t, "tm_test_certificate.json")
	rule := declaration.Admission.Rules[0]
	declaration.Admission.Rules = make([]declared.Rule, 8)
	for i := range declaration.Admission.Rules {
		declaration.Admission.Rules[i] = rule
	}
	manager := NewTopicManager(declaration)
	tests := []struct {
		name    string
		outputs int
		want    []uint32
	}{
		{"at_limit", 8, []uint32{0, 1, 2, 3, 4, 5, 6, 7}},
		{"one_past", 9, []uint32{0, 1, 2, 3, 4, 5, 6, 7}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			scripts := make([][]byte, test.outputs)
			for i := range scripts {
				scripts[i] = scriptBytes
			}
			tx := transactionWithScripts(scripts...)
			matches, err := manager.evaluate(context.Background(), tx)
			if err != nil {
				t.Fatal(err)
			}
			if got := matchTargets(matches); !slices.Equal(got, test.want) {
				t.Fatalf("targets = %v, want %v", got, test.want)
			}
		})
	}
}

func TestValueKeyLimitRefusesAdmission(t *testing.T) {
	hexPart := "51"
	scriptSource := true
	declaration := minimalDeclaration(declared.Rule{
		Name:   "key_limit",
		Script: declared.Script{Template: &declared.TemplateScript{Parts: []declared.TemplatePart{{Hex: &hexPart}}, Trailing: "any"}},
		Captures: declared.CaptureSet{{Name: "data", Capture: declared.Capture{
			From: declared.CaptureSource{Script: &scriptSource}, Type: "bytes",
		}}},
		Admit: declared.Admit{Output: "self"},
	})
	declaration.Lookup.Indexes = []declared.Index{{Name: "by_data", Capture: "data", Mode: "exact"}}
	manager := NewTopicManager(declaration)
	for _, test := range []struct {
		name string
		size int
		want bool
	}{
		{"at_limit", (declared.MaxValueKeyBytes - 2) / 2, true},
		{"one_past", (declared.MaxValueKeyBytes-2)/2 + 1, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			tx := transactionWithScripts(bytes.Repeat([]byte{0x51}, test.size))
			_, got, err := manager.Extract(context.Background(), tx, 0)
			if err != nil || got != test.want {
				t.Fatalf("Extract = %v, %v, want %v", got, err, test.want)
			}
		})
	}
}

func TestFixedEngineFailures(t *testing.T) {
	manager := NewTopicManager(minimalDeclaration(declared.Rule{}))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := manager.Extract(ctx, transactionWithScripts([]byte{0x51}), 0); !errors.Is(err, errCanceled) || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled error = %v, want both declared sentinel and context cancellation", err)
	}
	err := func() (err error) {
		defer manager.recoverPanic(&err)
		panic("transaction bytes")
	}()
	if err != errPanic {
		t.Fatalf("panic error = %v", err)
	}
}

func TestSingleOutputAllocationHasWideFence(t *testing.T) {
	hexPart := "51"
	manager := NewTopicManager(minimalDeclaration(declared.Rule{
		Name:   "allocation",
		Script: declared.Script{Template: &declared.TemplateScript{Parts: []declared.TemplatePart{{Hex: &hexPart}}, Trailing: "any"}},
		Admit:  declared.Admit{Output: "self"},
	}))
	tx := transactionWithScripts(bytes.Repeat([]byte{0x51}, maxLockingScriptBytes))
	result := testing.Benchmark(func(b *testing.B) {
		for range b.N {
			if _, _, err := manager.Extract(context.Background(), tx, 0); err != nil {
				b.Fatal(err)
			}
		}
	})
	if allocated := result.AllocedBytesPerOp(); allocated > 16<<20 {
		t.Fatalf("allocated %d bytes/op, wide fence is %d", allocated, 16<<20)
	}
	t.Logf("single 4 MiB output: %s, %d bytes/op", result.String(), result.AllocedBytesPerOp())
}

func BenchmarkSingleMaxScriptOutput(b *testing.B) {
	hexPart := "51"
	manager := NewTopicManager(minimalDeclaration(declared.Rule{
		Name:   "benchmark",
		Script: declared.Script{Template: &declared.TemplateScript{Parts: []declared.TemplatePart{{Hex: &hexPart}}, Trailing: "any"}},
		Admit:  declared.Admit{Output: "self"},
	}))
	tx := transactionWithScripts(bytes.Repeat([]byte{0x51}, maxLockingScriptBytes))
	b.ReportAllocs()
	b.SetBytes(maxLockingScriptBytes)
	b.ResetTimer()
	for range b.N {
		if _, _, err := manager.Extract(context.Background(), tx, 0); err != nil {
			b.Fatal(err)
		}
	}
}

func minimalDeclaration(rule declared.Rule) *declared.Declaration {
	return &declared.Declaration{
		MemberMatch: declared.MemberMatchExact,
		Admission: declared.Admission{
			Scan:        "all_outputs",
			Rules:       []declared.Rule{rule},
			SpentInputs: "remove",
		},
	}
}
