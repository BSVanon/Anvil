package wallet

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"time"

	"github.com/BSVanon/Anvil/internal/logaddr"
	"github.com/BSVanon/Anvil/internal/logquiet"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

const (
	walletRetryInterval   = 5 * time.Minute
	walletRetryMinimumAge = 2 * time.Minute
	walletRetryStackLimit = 4096
)

type waitingTransactionSender interface {
	SendWaitingTransactions(context.Context, time.Duration) (*wdk.ProcessActionResult, error)
}

func (nw *NodeWallet) startWaitingTransactionRetry(interval, minimumAge time.Duration) {
	if nw.logger == nil {
		nw.logger = slog.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	nw.retryStop = cancel
	nw.retryDone = make(chan struct{})
	go func() {
		defer close(nw.retryDone)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				nw.retryWaitingTransactions(ctx, minimumAge)
			}
		}
	}()
}

func (nw *NodeWallet) retryWaitingTransactions(ctx context.Context, minimumAge time.Duration) {
	defer func() {
		if recovered := recover(); recovered != nil {
			stack := debug.Stack()
			if len(stack) > walletRetryStackLimit {
				stack = stack[:walletRetryStackLimit]
			}
			nw.logger.ErrorContext(ctx, "wallet retry of waiting transactions panicked",
				"panic_type", fmt.Sprintf("%T", recovered), "stack", logaddr.PanicStack(string(stack)))
		}
	}()
	lines := &quietLineCounter{}
	retryCtx := withQuietLineCounter(logquiet.With(ctx), lines)
	result, err := nw.storage.SendWaitingTransactions(retryCtx, minimumAge)
	refused := refusedRetryCountsOf(result)
	switch {
	case err != nil:
		nw.logger.WarnContext(ctx, "wallet retry of waiting transactions failed",
			"error_class", netguard.ErrorClass(err), "quieted_lines", lines.load(),
			"double_spend", refused.doubleSpend, "service_error", refused.serviceError,
			"invalid_tx", refused.invalidTx, "other_refusal", refused.other)
	case refused.any():
		nw.logger.WarnContext(ctx, "wallet retry of waiting transactions: some were not accepted",
			"quieted_lines", lines.load(),
			"double_spend", refused.doubleSpend, "service_error", refused.serviceError,
			"invalid_tx", refused.invalidTx, "other_refusal", refused.other)
	}
}

// refusedRetryCounts counts the retried transactions the library reported
// as not accepted without returning an error (its soft per-transaction
// outcomes). The library's own warning for each names the txid and is
// quieted to debug, so this txid-free count is what the operator sees.
type refusedRetryCounts struct{ doubleSpend, serviceError, invalidTx, other int }

func refusedRetryCountsOf(result *wdk.ProcessActionResult) refusedRetryCounts {
	var c refusedRetryCounts
	if result == nil {
		return c
	}
	for _, r := range result.NotDelayedResults {
		switch r.Status {
		case wdk.ReviewActionResultStatusSuccess:
		case wdk.ReviewActionResultStatusDoubleSpend:
			c.doubleSpend++
		case wdk.ReviewActionResultStatusServiceError:
			c.serviceError++
		case wdk.ReviewActionResultStatusInvalidTx:
			c.invalidTx++
		default:
			c.other++
		}
	}
	return c
}

func (c refusedRetryCounts) any() bool { return c != refusedRetryCounts{} }
