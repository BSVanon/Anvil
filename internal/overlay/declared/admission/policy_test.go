package admission

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func selfTaggedRule(tag string) declared.Rule {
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
		Admit:  declared.Admit{Output: "self"},
	}
}

func TestSingleMatchCountsOnlyOutputsThatSatisfyRules(t *testing.T) {
	declaration := minimalDeclaration(selfTaggedRule("hit"))
	declaration.Admission.Scan = "single_match"
	manager := NewTopicManager(declaration)

	one := transactionWithScripts(safeReturn("hit"), []byte{0x51})
	instructions, err := manager.IdentifyAdmissibleOutputs(t.Context(), beefFor(t, one), one.TxID(), nil)
	if err != nil || len(instructions.OutputsToAdmit) != 1 || instructions.OutputsToAdmit[0] != 0 {
		t.Fatalf("one match: instructions=%+v err=%v", instructions, err)
	}

	two := transactionWithScripts(safeReturn("hit"), []byte{0x51}, safeReturn("hit"))
	instructions, err = manager.IdentifyAdmissibleOutputs(t.Context(), beefFor(t, two), two.TxID(), nil)
	if !errors.Is(err, ErrTopicMultipleMatches) || len(instructions.OutputsToAdmit) != 0 {
		t.Fatalf("two matches: instructions=%+v err=%v", instructions, err)
	}
}

func TestMaxTxBEEFBytesUsesExactStoredChargeBoundary(t *testing.T) {
	declaration := minimalDeclaration(selfTaggedRule("hit"))
	tx := transactionWithScripts(safeReturn("hit"), bytes.Repeat([]byte{0x51}, 2048))
	beef := beefFor(t, tx)
	stored, err := storage.StorableBEEFBytes(beef, nil)
	if err != nil || len(stored) < 1024 {
		t.Fatalf("stored BEEF size=%d err=%v", len(stored), err)
	}

	exact := uint64(len(stored))
	declaration.Admission.MaxTxBEEFBytes = &exact
	if instructions, err := NewTopicManager(declaration).IdentifyAdmissibleOutputs(t.Context(), beef, tx.TxID(), nil); err != nil || len(instructions.OutputsToAdmit) != 1 {
		t.Fatalf("exact boundary: instructions=%+v err=%v", instructions, err)
	}

	oneUnder := exact - 1
	declaration.Admission.MaxTxBEEFBytes = &oneUnder
	gaspCtx := provenance.WithGASPSync(t.Context())
	if _, err := NewTopicManager(declaration).IdentifyAdmissibleOutputs(gaspCtx, beef, tx.TxID(), nil); !errors.Is(err, ErrTopicTxBEEFTooLarge) {
		t.Fatalf("one byte over cap: %v", err)
	}
}

func TestDefaultLocalMempoolAdmissionIgnoresNetworkDoubleSpend(t *testing.T) {
	declaration := minimalDeclaration(selfTaggedRule("hit"))
	manager := NewTopicManager(declaration)
	calls := 0
	manager.SetNetworkCheck(func(context.Context, *transaction.Beef, *chainhash.Hash) error {
		calls++
		return ErrNetworkDoubleSpend
	})
	tx := transactionWithScripts(safeReturn("hit"))
	instructions, err := manager.IdentifyAdmissibleOutputs(t.Context(), beefFor(t, tx), tx.TxID(), nil)
	if err != nil || len(instructions.OutputsToAdmit) != 1 || calls != 0 {
		t.Fatalf("instructions=%+v err=%v network_calls=%d", instructions, err, calls)
	}
}

func TestNetworkCheckRunsLastOnlyForMatchingOptIn(t *testing.T) {
	declaration := minimalDeclaration(selfTaggedRule("hit"))
	declaration.Admission.AdmitOn = "network_accepted"
	manager := NewTopicManager(declaration)
	order := make([]string, 0, 2)
	manager.SetAdmissionCheck(func() error {
		order = append(order, "quota")
		return nil
	})
	manager.SetNetworkCheck(func(context.Context, *transaction.Beef, *chainhash.Hash) error {
		order = append(order, "network")
		return nil
	})

	miss := transactionWithScripts(safeReturn("miss"))
	if _, err := manager.IdentifyAdmissibleOutputs(t.Context(), beefFor(t, miss), miss.TxID(), nil); err != nil || len(order) != 0 {
		t.Fatalf("miss: order=%v err=%v", order, err)
	}
	hit := transactionWithScripts(safeReturn("hit"))
	if _, err := manager.IdentifyAdmissibleOutputs(t.Context(), beefFor(t, hit), hit.TxID(), nil); err != nil {
		t.Fatal(err)
	}
	if len(order) != 2 || order[0] != "quota" || order[1] != "network" {
		t.Fatalf("order=%v", order)
	}
}

func TestNetworkCheckMemoIsPerSubmitContext(t *testing.T) {
	declaration := minimalDeclaration(selfTaggedRule("hit"))
	declaration.Admission.AdmitOn = "network_accepted"
	manager := NewTopicManager(declaration)
	calls := 0
	manager.SetNetworkCheck(func(context.Context, *transaction.Beef, *chainhash.Hash) error {
		calls++
		return nil
	})
	tx := transactionWithScripts(safeReturn("hit"))
	beef := beefFor(t, tx)
	ctx := WithNetworkCheckMemo(context.Background())
	for range 2 {
		if _, err := manager.IdentifyAdmissibleOutputs(ctx, beef, tx.TxID(), nil); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Fatalf("memoized calls=%d, want 1", calls)
	}
	if _, err := manager.IdentifyAdmissibleOutputs(WithNetworkCheckMemo(context.Background()), beef, tx.TxID(), nil); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("fresh-submit calls=%d, want 2", calls)
	}
}
