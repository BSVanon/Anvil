package wallet

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

type failingWaitingSender struct {
	logger *slog.Logger
	txid   string
}

func (s failingWaitingSender) SendWaitingTransactions(ctx context.Context, _ time.Duration) (*wdk.ProcessActionResult, error) {
	s.logger.ErrorContext(ctx, "Failed to broadcast waiting batch", "batchName", s.txid)
	return nil, fmt.Errorf("broadcast waiting batch %s: refused", s.txid)
}

func TestWaitingTransactionRetryQuietsTxidsWithoutReconcileCount(t *testing.T) {
	var output bytes.Buffer
	base := slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelDebug}))
	reconcileLines := &reconcileLineCounter{}
	txid := strings.Repeat("a", 64)
	nw := &NodeWallet{
		logger: base,
		storage: failingWaitingSender{
			logger: newReconcileLogger(base, reconcileLines),
			txid:   txid,
		},
	}

	nw.retryWaitingTransactions(context.Background(), time.Minute)

	var libraryDebug, retryWarning bool
	for _, line := range strings.Split(strings.TrimSpace(output.String()), "\n") {
		var record struct {
			Level        string `json:"level"`
			Message      string `json:"msg"`
			Error        string `json:"error"`
			QuietedLines int64  `json:"quieted_lines"`
		}
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("decode log record: %v\n%s", err, line)
		}
		if record.Level != "DEBUG" {
			requireNo64Hex(t, line)
		}
		if record.Level == "DEBUG" && record.Message == "Failed to broadcast waiting batch" && strings.Contains(line, txid) {
			libraryDebug = true
		}
		if record.Level == "WARN" && record.Message == "wallet retry of waiting transactions failed" {
			if record.Error != "broadcast waiting batch <txid>: refused" || record.QuietedLines != 1 {
				t.Fatalf("retry warning=%+v", record)
			}
			retryWarning = true
		}
	}
	if !libraryDebug || !retryWarning {
		t.Fatalf("library debug=%v retry warning=%v logs:\n%s", libraryDebug, retryWarning, output.String())
	}
	if got := reconcileLines.load(); got != 0 {
		t.Fatalf("reconcile line count=%d, want 0", got)
	}
}
