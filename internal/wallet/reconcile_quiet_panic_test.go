package wallet

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// TestRunWalletPostQuietPanicNamesOnlyItsType is N1: a post that panics on a
// log-quiet context with a value carrying a txid puts that value into no log
// line, at any level, and into no part of the result: only the panic's type.
// An unmarked caller gets the same type-only detail.
func TestRunWalletPostQuietPanicNamesOnlyItsType(t *testing.T) {
	carried := strings.Repeat("7e", 32)
	txid := strings.Repeat("ab", 32)
	logs := &lockedBuffer{}
	logger := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	svc := NewAnvilServices(nil, nil, nil, logger)

	result := svc.runWalletPost(withReconcileMark(context.Background()), txid, func() wdk.PostedTxID {
		panic("upstream reply for " + carried)
	})
	if result.TxID != txid || result.Result != wdk.PostedTxIDResultError || result.Error == nil {
		t.Fatalf("a quiet panic's result=%+v, want the ambiguous result", result)
	}
	answer := result.Data + " " + result.Error.Error()
	if strings.Contains(answer, carried) || !strings.Contains(answer, "string") {
		t.Fatalf("a quiet panic's result carries the panic value or no type: %q", answer)
	}
	text := logs.String()
	if strings.Contains(text, carried) {
		t.Fatalf("a quiet panic's value reached the logs:\n%s", text)
	}
	if !strings.Contains(text, `"panic_type":"string"`) || !strings.Contains(text, "post panicked") {
		t.Fatalf("a quiet panic's type was not logged:\n%s", text)
	}

	result = svc.runWalletPost(context.Background(), txid, func() wdk.PostedTxID {
		panic("upstream reply for " + carried)
	})
	if result.TxID != txid || result.Result != wdk.PostedTxIDResultError ||
		result.Error == nil || result.Data != "wallet broadcast panicked: string" ||
		result.Error.Error() != "ambiguous broadcaster answer: wallet broadcast panicked: string" ||
		strings.Contains(result.Data+" "+result.Error.Error(), carried) {
		t.Fatalf("an unmarked panic's result=%+v, want the ambiguous result with the panic type", result)
	}
	text = logs.String()
	if strings.Count(text, `"panic_type":"string"`) != 2 || strings.Count(text, "post panicked") != 2 {
		t.Fatalf("both panic diagnostics must report the type:\n%s", text)
	}
	if strings.Contains(text, carried) || strings.Contains(text, txid) {
		t.Fatalf("a panic value or transaction id reached the logs:\n%s", text)
	}
}
