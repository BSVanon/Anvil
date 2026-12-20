package legacyshim

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

func TestLegacyLookupAnswerReportsBoundedPage(t *testing.T) {
	outputs := make([]legacyAdmittedOutput, 100)
	for i := range outputs {
		outputs[i].OutputScript = make([]byte, 64<<10)
	}
	answer := &legacyLookupAnswer{Type: "output-list", Outputs: outputs}
	result := lookupguard.Result{}
	body, err := capLegacyAnswer(answer, &result, 20)
	if err != nil {
		t.Fatalf("cap legacy answer: %v", err)
	}
	if int64(len(body)) > routeguard.LookupAllowance {
		t.Fatalf("answer is %d bytes, cap is %d", len(body), routeguard.LookupAllowance)
	}
	if !result.Truncated || result.Next != 20+len(answer.Outputs) {
		t.Fatalf("pagination = truncated %v, next %d, outputs %d", result.Truncated, result.Next, len(answer.Outputs))
	}
}

func TestLegacyLookupAnswerServesHonestSetWhole(t *testing.T) {
	outputs := make([]legacyAdmittedOutput, 50)
	for i := range outputs {
		outputs[i].OutputScript = make([]byte, 64<<10)
	}
	answer := &legacyLookupAnswer{Type: "output-list", Outputs: outputs}
	result := lookupguard.Result{}
	body, err := capLegacyAnswer(answer, &result, 0)
	if err != nil {
		t.Fatalf("cap legacy answer: %v", err)
	}
	if result.Truncated || len(answer.Outputs) != len(outputs) {
		t.Fatalf("page = truncated %v, outputs %d", result.Truncated, len(answer.Outputs))
	}
	if int64(len(body)) > routeguard.LookupAllowance {
		t.Fatalf("answer is %d bytes, cap is %d", len(body), routeguard.LookupAllowance)
	}
}

func TestLegacyLookupAnswerOmitsOversizedOutput(t *testing.T) {
	answer := &legacyLookupAnswer{Type: "output-list", Outputs: []legacyAdmittedOutput{
		{OutputScript: make([]byte, 7<<20)},
		{OutputScript: make([]byte, 1<<20)},
	}}
	result := lookupguard.Result{}
	body, err := capLegacyAnswer(answer, &result, 0)
	if err != nil {
		t.Fatalf("cap legacy answer: %v", err)
	}
	if result.Truncated || result.Omitted != 1 || len(answer.Outputs) != 1 {
		t.Fatalf("page = %#v, outputs %d", result, len(answer.Outputs))
	}
	if int64(len(body)) > routeguard.LookupAllowance {
		t.Fatalf("answer is %d bytes, cap is %d", len(body), routeguard.LookupAllowance)
	}
}

func TestBoundLegacyTrimUsesDeferredSelectionOmissions(t *testing.T) {
	metadata := func(size int) json.RawMessage {
		return json.RawMessage(`"` + strings.Repeat("x", size) + `"`)
	}
	positions := []lookupguard.OutputPosition{
		{Cursor: 3, Omitted: 1},
		{Cursor: 9, Omitted: 1},
		{Cursor: 12, Omitted: 2},
	}
	answer := &legacyLookupAnswer{
		Type: "output-list",
		Outputs: []legacyAdmittedOutput{
			{Metadata: metadata(4 << 20)},
			{Metadata: metadata(9 << 20)},
			{Metadata: metadata(4 << 20)},
		},
		positions: positions,
	}
	result := lookupguard.Result{Positions: positions, Omitted: 4}
	body, err := capLegacyAnswer(answer, &result, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Truncated || result.Next != 12 || result.Omitted != 3 || len(answer.Outputs) != 1 {
		t.Fatalf("page = %+v, outputs = %d", result, len(answer.Outputs))
	}
	if int64(len(body)) > routeguard.LookupAllowance {
		t.Fatalf("answer is %d bytes, cap is %d", len(body), routeguard.LookupAllowance)
	}
}

func TestBoundLegacyConversionRetainsOnlyOnePage(t *testing.T) {
	const count = 800
	lock := script.Script{script.OpTRUE}
	tx := overlaytest.SpendingTx(t, &transaction.TransactionOutput{Satoshis: 1, LockingScript: &lock})
	beef, err := transaction.NewBeefFromTransaction(tx)
	require.NoError(t, err)
	body, err := beef.AtomicBytes(tx.TxID())
	require.NoError(t, err)
	result := lookupguard.Result{Answer: &lookup.LookupAnswer{Type: lookup.AnswerTypeOutputList}}
	for i := range count {
		result.Answer.Outputs = append(result.Answer.Outputs, &lookup.OutputListItem{Beef: body})
		result.Positions = append(result.Positions, lookupguard.OutputPosition{Cursor: i + 1})
	}
	calls := 0
	shim := &Shim{Metadata: map[string]func(*transaction.Outpoint) (json.RawMessage, bool, error){
		"ls_bound": func(*transaction.Outpoint) (json.RawMessage, bool, error) {
			calls++
			return json.RawMessage(`{"value":"` + strings.Repeat("x", 12<<10) + `"}`), true, nil
		},
	}}

	page, err := shim.convertBoundLegacyPage(t.Context(), "ls_bound", &result)
	require.NoError(t, err)
	require.True(t, result.Truncated)
	require.NotEmpty(t, page.Outputs)
	require.Less(t, calls, count)
	require.Equal(t, len(page.Outputs)+1, calls)
	require.Equal(t, calls, result.Next)
	require.Zero(t, result.Omitted)

	retained := len(`{"type":"output-list","outputs":[]}`) + len(page.Outputs) - 1
	for _, output := range page.Outputs {
		retained += len(output)
	}
	require.LessOrEqual(t, int64(retained), routeguard.LookupAllowance)
	require.Greater(t, int64(retained+1+len(page.Outputs[0])), routeguard.LookupAllowance)
	encoded, err := json.Marshal(page)
	require.NoError(t, err)
	require.Len(t, encoded, retained)
}
