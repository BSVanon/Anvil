package topics

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	anvilov "github.com/BSVanon/Anvil/internal/overlay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// cutoffContext reports no error for its first `allow` Err calls and Canceled
// from then on, so a test can end an admission loop at an exact output without
// a clock.
type cutoffContext struct {
	context.Context
	allow int32
	calls atomic.Int32
}

func (c *cutoffContext) Err() error {
	if c.calls.Add(1) > c.allow {
		return context.Canceled
	}
	return nil
}

// Every manager whose admission can cost work for each output checks the
// submit's context at each output: a context that ends part-way ends the loop
// there with the context's error, however many outputs the transaction has.
// Removing a manager's check lets the loop run every output and return nil.
func TestEveryManagerChecksTheContextPerOutput(t *testing.T) {
	const outputs = 40
	const allow = 3
	tx := transaction.NewTransaction()
	for range outputs {
		tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: script.NewFromBytes([]byte{0x51})})
	}
	managers := map[string]anvilov.ContextAdmitter{
		"uhrp":       NewUHRPTopicManager(),
		"identity":   NewIdentityTopicManager(),
		"kvstore":    NewKVStoreTopicManager(),
		"messagebox": NewMessageBoxTopicManager(),
	}
	for name, manager := range managers {
		t.Run(name, func(t *testing.T) {
			ctx := &cutoffContext{Context: context.Background(), allow: allow}
			inst, err := manager.AdmitContext(ctx, tx.Bytes(), nil)
			if !errors.Is(err, context.Canceled) || inst != nil {
				t.Fatalf("admission whose context ended after %d outputs returned %v, err=%v; want the context's error", allow, inst, err)
			}
			if got := ctx.calls.Load(); got != allow+1 {
				t.Fatalf("context checked %d times, want %d: the loop did not stop at the first output past the cut", got, allow+1)
			}
		})
	}
}
