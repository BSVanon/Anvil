package spendwatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/logquiet"
	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type panicTransactionSource string

func (p panicTransactionSource) Tx(context.Context, string) (*transaction.Transaction, error) {
	panic(string(p))
}

func (p panicTransactionSource) TransactionWithHeight(context.Context, string) (*transaction.Transaction, uint32, error) {
	panic(string(p))
}

func (p panicTransactionSource) TransactionHeight(context.Context, string, *transaction.Transaction) (uint32, error) {
	panic(string(p))
}

func TestVerificationSourcePanicsNameOnlyTheirType(t *testing.T) {
	const marker = "transaction-source-panic-marker"
	txid := strings.Repeat("b", 64)
	source := panicTransactionSource(marker + " " + txid)
	t.Run("transaction", func(t *testing.T) {
		tx, err := fetchVerificationTransaction(t.Context(), source, txid)
		if tx != nil || err == nil || err.Error() != "transaction source panicked: string" {
			t.Fatalf("transaction = %v, error = %v", tx, err)
		}
	})
	t.Run("transaction with height", func(t *testing.T) {
		tx, height, err := fetchVerificationTransactionWithHeight(t.Context(), source, txid)
		if tx != nil || height != 0 || err == nil || err.Error() != "transaction source panicked: string" {
			t.Fatalf("transaction = %v, height = %d, error = %v", tx, height, err)
		}
	})
	t.Run("height", func(t *testing.T) {
		height, err := fetchVerificationHeight(t.Context(), source, txid, nil)
		if height != 0 || err == nil || err.Error() != "transaction height source panicked: string" {
			t.Fatalf("height = %d, error = %v", height, err)
		}
	})
}

func TestSpendVerificationPanicDoesNotReportIdentifiers(t *testing.T) {
	const marker = "spend-verifier-panic-marker"
	outpoint := fakeOutpoint(100)
	spender := strings.Repeat("c", 64)
	provider := newProviderStub(t).set(txsource.WhatsOnChain, answerSpentBy(spender))
	var logs bytes.Buffer
	w := New(Config{
		RequestGap: time.Nanosecond,
		Logger:     slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Verifier:   func(context.Context, string, string) (int, error) { panic(marker) },
		Providers:  provider.providers(t, txsource.WhatsOnChain),
	})
	for _, run := range []struct {
		ctx   context.Context
		level string
	}{
		{t.Context(), "WARN"},
		{logquiet.With(t.Context()), "DEBUG"},
	} {
		logs.Reset()
		spent, txid, err := w.Check(run.ctx, outpoint)
		if spent || txid != "" || !errors.Is(err, errNoUsableAnswer) {
			t.Fatalf("spend = %t, txid = %q, error = %v", spent, txid, err)
		}
		if got := err.Error(); strings.Contains(got, marker) || strings.Contains(got, spender) ||
			!strings.Contains(got, "spend verifier panicked: string") {
			t.Errorf("unsafe spend verification error: %q", got)
		}
		matched := 0
		for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
			var record struct {
				Level    string `json:"level"`
				Provider string `json:"provider"`
				Class    string `json:"error_class"`
				Panic    string `json:"panic"`
				Error    string `json:"error"`
			}
			if err := json.Unmarshal([]byte(line), &record); err != nil {
				t.Fatalf("decode spend verification report: %v", err)
			}
			if record.Panic == "" {
				continue
			}
			matched++
			if record.Panic != "verification_panic" || record.Level != run.level ||
				record.Provider != txsource.WhatsOnChain ||
				record.Class != "other" || record.Error != "" {
				t.Errorf("unexpected %s verification report: %s", run.level, line)
			}
		}
		if got := logs.String(); matched != 1 || strings.Contains(got, marker) ||
			strings.Contains(got, outpoint) || strings.Contains(got, spender) ||
			strings.Contains(got, "spend verifier panicked: string") {
			t.Fatalf("expected one fixed-code %s verification report, got:\n%s", run.level, got)
		}
	}
}
