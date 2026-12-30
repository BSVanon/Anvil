package v3engine

import (
	"context"
	"errors"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
)

const owedRetryInterval = time.Minute
const owedRetryMax = time.Hour

type owedRetry struct {
	due   time.Time
	delay time.Duration
}

// StartCompletionRetries starts the engine's periodic completion worker and
// returns a stop function that joins it before the caller closes storage.
func StartCompletionRetries(eng *engine.Engine, now func() time.Time) func() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(owedRetryInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				RetryOwedDue(ctx, eng, now())
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

// RetryOwedDue runs the periodic pass for the given clock time.
func RetryOwedDue(ctx context.Context, eng *engine.Engine, now time.Time) {
	c := completionFor(eng)
	if c == nil {
		return
	}
	c.retryMu.Lock()
	defer c.retryMu.Unlock()

	pairs, err := c.store.OwedPairs(ctx)
	c.logFailure(err)
	if ctx.Err() != nil {
		return
	}
	remaining := make(map[storage.OwedPair]owedRetry)
	for _, pair := range pairs {
		if ctx.Err() != nil {
			return
		}
		retry := c.retries[pair]
		if now.Before(retry.due) {
			remaining[pair] = retry
			continue
		}
		err := c.CompleteOwed(context.WithValue(ctx, owedAttemptTime{}, now), eng, pair, false)
		if errors.Is(err, ErrCompletionBusy) {
			remaining[pair] = retry
		} else if err != nil {
			c.logFailure(err)
			retry.delay = min(owedRetryMax, max(owedRetryInterval, 2*retry.delay))
			retry.due = now.Add(retry.delay)
			remaining[pair] = retry
		}
	}
	c.retries = remaining
}
