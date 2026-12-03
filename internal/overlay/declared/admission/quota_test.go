package admission

import (
	"context"
	"errors"
	"testing"
)

func TestAdmissionCheckRefusesBeforeReturningMatchingOutputs(t *testing.T) {
	declaration := loadDeclaration(t, "tm_test_tagged.json")
	manager := NewTopicManager(declaration)
	good, _ := taggedTransactions(t)
	want := errors.New("quota reached")
	calls := 0
	manager.SetAdmissionCheck(func() error {
		calls++
		return want
	})
	instructions, err := manager.IdentifyAdmissibleOutputs(context.Background(), beefFor(t, good), good.TxID(), nil)
	if !errors.Is(err, want) || len(instructions.OutputsToAdmit) != 0 || calls != 1 {
		t.Fatalf("instructions=%+v error=%v calls=%d", instructions, err, calls)
	}
}
