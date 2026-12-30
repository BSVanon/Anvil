package v3engine

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

func TestCompletionRetryStopJoinsCallback(t *testing.T) {
	const topic, service = topics.KVStoreTopicName, topics.KVStoreLookupServiceName
	eng, _ := newTestEngine(t)
	kv, ok := eng.GetLookupService(service)
	require.True(t, ok)
	tx := overlaytest.SpendingTx(t, &transaction.TransactionOutput{
		LockingScript: &script.Script{script.OpTRUE}, Satoshis: 1,
	})
	beef, err := transaction.NewBeefFromTransaction(tx)
	require.NoError(t, err)
	store := completionFor(eng).store
	require.NoError(t, store.InsertOutputs(t.Context(), topic, tx.TxID(), []uint32{0}, nil, beef, nil))

	// Keep unrelated node and database goroutines outside the bubble.
	synctest.Test(t, func(t *testing.T) {
		entered, cancelled, held := make(chan struct{}), make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(held) })
		eng.RegisterLookupService(service, lateOwedAdmission{LookupService: kv, admit: func(ctx context.Context, _ *engine.OutputAdmittedByTopic) error {
			close(entered)
			<-ctx.Done()
			close(cancelled)
			<-held
			return ctx.Err()
		}})
		stop := sync.OnceFunc(StartCompletionRetries(eng, time.Now))
		defer stop()
		defer release()
		select {
		case <-entered:
		case <-time.After(2 * owedRetryInterval):
			t.Fatal("completion worker did not start the owed admission")
		}
		stopped := make(chan struct{})
		go func() {
			stop()
			close(stopped)
		}()
		select {
		case <-cancelled:
		case <-time.After(time.Second):
			t.Fatal("stop did not cancel the owed admission")
		}

		synctest.Wait()
		select {
		case <-stopped:
			t.Error("stop returned before the admission callback exited")
		default:
		}
		release()
		select {
		case <-stopped:
		case <-time.After(time.Second):
			t.Fatal("stop did not join the worker after release")
		}
	})
}
