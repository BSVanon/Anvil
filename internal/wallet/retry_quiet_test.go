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
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk/primitives"
)

const retryStorePath = "/private/retry/store"

type failingWaitingSender struct {
	logger *slog.Logger
	txid   string
}

func (s failingWaitingSender) SendWaitingTransactions(ctx context.Context, _ time.Duration) (*wdk.ProcessActionResult, error) {
	s.logger.ErrorContext(ctx, "Failed to broadcast waiting batch", "batchName", s.txid)
	return nil, fmt.Errorf("broadcast waiting batch %s: refused by %s", s.txid, retryStorePath)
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
			ErrorClass   string `json:"error_class"`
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
			if record.ErrorClass != "other" || record.QuietedLines != 1 || strings.Contains(line, retryStorePath) {
				t.Fatalf("retry warning=%s", line)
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

type softRefusingWaitingSender struct {
	logger *slog.Logger
	txid   string
}

func (s softRefusingWaitingSender) SendWaitingTransactions(ctx context.Context, _ time.Duration) (*wdk.ProcessActionResult, error) {
	s.logger.WarnContext(ctx, "Problematic broadcast result", "txID", s.txid, "status", "serviceError")
	return &wdk.ProcessActionResult{NotDelayedResults: []wdk.ReviewActionResult{
		{TxID: primitives.TXIDHexString(s.txid), Status: wdk.ReviewActionResultStatusServiceError},
		{TxID: primitives.TXIDHexString(s.txid), Status: wdk.ReviewActionResultStatusInvalidTx},
		{TxID: primitives.TXIDHexString(s.txid), Status: wdk.ReviewActionResultStatusSuccess},
	}}, nil
}

func TestWaitingTransactionRetryCountsSoftRefusalsWithoutTxids(t *testing.T) {
	var output bytes.Buffer
	base := slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelDebug}))
	txid := strings.Repeat("b", 64)
	nw := &NodeWallet{logger: base, storage: softRefusingWaitingSender{
		logger: newReconcileLogger(base, &reconcileLineCounter{}), txid: txid}}

	nw.retryWaitingTransactions(context.Background(), time.Minute)

	var warned bool
	for _, line := range strings.Split(strings.TrimSpace(output.String()), "\n") {
		var record struct {
			Level        string `json:"level"`
			Message      string `json:"msg"`
			QuietedLines int64  `json:"quieted_lines"`
			ServiceError int    `json:"service_error"`
			InvalidTx    int    `json:"invalid_tx"`
			DoubleSpend  int    `json:"double_spend"`
			Other        int    `json:"other_refusal"`
		}
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("decode log record: %v\n%s", err, line)
		}
		if record.Level != "DEBUG" {
			requireNo64Hex(t, line)
		}
		if record.Level == "WARN" && strings.HasPrefix(record.Message, "wallet retry of waiting transactions") {
			if record.ServiceError != 1 || record.InvalidTx != 1 || record.DoubleSpend != 0 ||
				record.Other != 0 || record.QuietedLines != 1 {
				t.Fatalf("retry warning=%+v", record)
			}
			warned = true
		}
	}
	if !warned {
		t.Fatalf("no operator-visible warning for soft refusals; logs:\n%s", output.String())
	}
}

func TestWaitingTransactionRetryAllAcceptedStaysQuiet(t *testing.T) {
	var output bytes.Buffer
	nw := &NodeWallet{logger: slog.New(slog.NewJSONHandler(&output, nil)),
		storage: acceptingWaitingSender{}}
	nw.retryWaitingTransactions(context.Background(), time.Minute)
	if output.Len() != 0 {
		t.Fatalf("all-accepted retry logged:\n%s", output.String())
	}
}

type acceptingWaitingSender struct{}

func (acceptingWaitingSender) SendWaitingTransactions(context.Context, time.Duration) (*wdk.ProcessActionResult, error) {
	return &wdk.ProcessActionResult{NotDelayedResults: []wdk.ReviewActionResult{
		{Status: wdk.ReviewActionResultStatusSuccess}}}, nil
}
