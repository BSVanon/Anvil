package wallet

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"runtime/debug"
	"time"

	"github.com/BSVanon/Anvil/internal/logquiet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

const (
	walletRetryInterval   = 5 * time.Minute
	walletRetryMinimumAge = 2 * time.Minute
	walletRetryStackLimit = 4096
)

var txidRun = regexp.MustCompile(`(?i)[0-9a-f]{64,}`)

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
				"panic", boundedWalletAnswer(fmt.Sprint(recovered)), "stack", string(stack))
		}
	}()
	lines := &quietLineCounter{}
	retryCtx := withQuietLineCounter(logquiet.With(ctx), lines)
	if _, err := nw.storage.SendWaitingTransactions(retryCtx, minimumAge); err != nil {
		nw.logger.WarnContext(ctx, "wallet retry of waiting transactions failed",
			"error", txidRun.ReplaceAllString(err.Error(), "<txid>"),
			"quieted_lines", lines.load())
	}
}
