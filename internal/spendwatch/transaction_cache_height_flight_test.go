package spendwatch

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type delayedHeightSource struct {
	tx      *transaction.Transaction
	started chan struct{}
	release chan struct{}
	once    sync.Once
	calls   atomic.Int32
}

func (s *delayedHeightSource) Tx(context.Context, string) (*transaction.Transaction, error) {
	return s.tx, nil
}

func (s *delayedHeightSource) TransactionHeight(ctx context.Context, _ string, _ *transaction.Transaction) (uint32, error) {
	s.calls.Add(1)
	s.once.Do(func() { close(s.started) })
	select {
	case <-s.release:
		return 900_000, nil
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

func TestTransactionHeightFlightSurvivesLeaderCancellation(t *testing.T) {
	tx := transaction.NewTransaction()
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &script.Script{script.OpTRUE}})
	source := &delayedHeightSource{tx: tx, started: make(chan struct{}), release: make(chan struct{})}
	cache := NewCachedTransactionSource(source)
	cached, err := cache.Tx(context.Background(), tx.TxID().String())
	if err != nil {
		t.Fatal(err)
	}
	leaderCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	leader := make(chan error, 1)
	go func() {
		_, err := cache.TransactionHeight(leaderCtx, tx.TxID().String(), cached)
		leader <- err
	}()
	<-source.started
	type heightResult struct {
		height uint32
		err    error
	}
	follower := make(chan heightResult, 1)
	go func() {
		height, err := cache.TransactionHeight(context.Background(), tx.TxID().String(), cached)
		follower <- heightResult{height: height, err: err}
	}()
	if err := <-leader; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("leader err=%v, want its own deadline", err)
	}
	close(source.release)
	got := <-follower
	if got.err != nil || got.height != 900_000 {
		t.Fatalf("follower height=%d err=%v, want shared height 900000", got.height, got.err)
	}
	if calls := source.calls.Load(); calls != 1 {
		t.Fatalf("height source calls=%d, want one shared flight", calls)
	}
}
