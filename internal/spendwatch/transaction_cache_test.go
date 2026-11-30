package spendwatch

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type countedTransactionSource struct {
	mu      sync.Mutex
	txs     map[string]*transaction.Transaction
	fetches map[string]int
	parses  map[string]int
	heights map[string]int
}

func (s *countedTransactionSource) Tx(_ context.Context, txid string) (*transaction.Transaction, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fetches[txid]++
	s.parses[txid]++
	if tx := s.txs[txid]; tx != nil {
		return tx, nil
	}
	return nil, errors.New("missing transaction")
}

func (s *countedTransactionSource) TransactionHeight(_ context.Context, txid string, _ *transaction.Transaction) (uint32, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.heights[txid]++
	return UnminedTransactionHeight, nil
}

func (s *countedTransactionSource) counts(txid string) (fetches, parses, heights int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fetches[txid], s.parses[txid], s.heights[txid]
}

func TestThirtyOutputChecksShareOneFetchAndParsePerTransaction(t *testing.T) {
	const outputs = 30
	lock := script.Script{script.OpTRUE}
	source := transaction.NewTransaction()
	for range outputs {
		source.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &lock})
	}
	spend := transaction.NewTransaction()
	for i := range outputs {
		spend.AddInput(&transaction.TransactionInput{
			SourceTXID: source.TxID(), SourceTxOutIndex: uint32(i),
			UnlockingScript: &script.Script{}, SequenceNumber: transaction.DefaultSequenceNumber,
		})
	}
	spend.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &lock})
	base := &countedTransactionSource{
		txs: map[string]*transaction.Transaction{
			source.TxID().String(): source, spend.TxID().String(): spend,
		},
		fetches: make(map[string]int), parses: make(map[string]int), heights: make(map[string]int),
	}
	verify := ScriptVerifier(NewCachedTransactionSource(base))
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, outputs)
	for i := range outputs {
		wg.Add(1)
		go func(vout int) {
			defer wg.Done()
			<-start
			_, err := verify(context.Background(), fmt.Sprintf("%s_%d", source.TxID(), vout), spend.TxID().String())
			errs <- err
		}(i)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, txid := range []string{source.TxID().String(), spend.TxID().String()} {
		fetches, parses, heights := base.counts(txid)
		if fetches != 1 || parses != 1 || heights != 1 {
			t.Fatalf("%s: fetches=%d parses=%d heights=%d, want 1/1/1", txid, fetches, parses, heights)
		}
	}
}

type mismatchedTransactionSource struct {
	tx    *transaction.Transaction
	calls atomic.Int32
}

func (s *mismatchedTransactionSource) Tx(context.Context, string) (*transaction.Transaction, error) {
	s.calls.Add(1)
	return s.tx, nil
}

func TestParsedTransactionCacheRejectsMismatchedTxIDBeforeSharingOrCaching(t *testing.T) {
	tx := transaction.NewTransaction()
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &script.Script{script.OpTRUE}})
	source := &mismatchedTransactionSource{tx: tx}
	cache := NewCachedTransactionSource(source)
	requested := fmt.Sprintf("%064x", 99)
	for range 2 {
		if got, err := cache.Tx(context.Background(), requested); err == nil || got != nil {
			t.Fatalf("tx=%v err=%v, want a txid mismatch error", got != nil, err)
		}
	}
	entries, _ := cache.cacheStats()
	if entries != 0 || source.calls.Load() != 2 {
		t.Fatalf("entries=%d source calls=%d, want 0/2", entries, source.calls.Load())
	}
}

type delayedTransactionSource struct {
	tx      *transaction.Transaction
	started chan struct{}
	release chan struct{}
	once    sync.Once
	calls   atomic.Int32
}

func (s *delayedTransactionSource) Tx(ctx context.Context, _ string) (*transaction.Transaction, error) {
	s.calls.Add(1)
	s.once.Do(func() { close(s.started) })
	select {
	case <-s.release:
		return s.tx, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestParsedTransactionFlightSurvivesLeaderCancellation(t *testing.T) {
	tx := transaction.NewTransaction()
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &script.Script{script.OpTRUE}})
	source := &delayedTransactionSource{tx: tx, started: make(chan struct{}), release: make(chan struct{})}
	cache := NewCachedTransactionSource(source)
	leaderCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	leader := make(chan error, 1)
	go func() {
		_, err := cache.Tx(leaderCtx, tx.TxID().String())
		leader <- err
	}()
	<-source.started
	follower := make(chan error, 1)
	go func() {
		got, err := cache.Tx(context.Background(), tx.TxID().String())
		if err == nil && got.TxID().String() != tx.TxID().String() {
			err = errors.New("follower received the wrong transaction")
		}
		follower <- err
	}()
	if err := <-leader; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("leader err=%v, want its own deadline", err)
	}
	close(source.release)
	if err := <-follower; err != nil {
		t.Fatalf("live follower did not receive the shared result: %v", err)
	}
	if calls := source.calls.Load(); calls != 1 {
		t.Fatalf("source calls=%d, want one shared flight", calls)
	}
}

type blockingVerificationSource struct {
	active  atomic.Int32
	maximum atomic.Int32
	started chan struct{}
	release chan struct{}
}

type stubbornVerificationSource struct {
	started chan struct{}
	release chan struct{}
}

func (s *stubbornVerificationSource) Tx(context.Context, string) (*transaction.Transaction, error) {
	s.started <- struct{}{}
	<-s.release
	return nil, errors.New("released")
}

func (s *blockingVerificationSource) Tx(ctx context.Context, _ string) (*transaction.Transaction, error) {
	active := s.active.Add(1)
	defer s.active.Add(-1)
	for maximum := s.maximum.Load(); active > maximum && !s.maximum.CompareAndSwap(maximum, active); maximum = s.maximum.Load() {
	}
	s.started <- struct{}{}
	select {
	case <-s.release:
		return nil, errors.New("released")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestSpendVerificationBoundIsNodeWideAcrossCallers(t *testing.T) {
	const callers = maxConcurrentSpendVerifications + 4
	source := &blockingVerificationSource{started: make(chan struct{}, callers), release: make(chan struct{})}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			verify := ScriptVerifier(source)
			_, _ = verify(context.Background(), fakeOutpoint(i+500), fmt.Sprintf("%064x", i+1))
		}(i)
	}
	close(start)
	for i := 0; i < maxConcurrentSpendVerifications; i++ {
		<-source.started
	}
	select {
	case <-source.started:
		t.Fatal("more than the node-wide verification bound entered transaction fetch")
	case <-time.After(100 * time.Millisecond):
	}
	close(source.release)
	wg.Wait()
	if got := source.maximum.Load(); got != maxConcurrentSpendVerifications {
		t.Fatalf("maximum concurrent verifications=%d, want %d", got, maxConcurrentSpendVerifications)
	}
}

func TestScriptVerifierOverallDeadlineReleasesSlot(t *testing.T) {
	oldTimeout := spendVerificationTimeout
	spendVerificationTimeout = 50 * time.Millisecond
	t.Cleanup(func() { spendVerificationTimeout = oldTimeout })
	source := &stubbornVerificationSource{started: make(chan struct{}, 1), release: make(chan struct{})}
	done := make(chan error, 1)
	go func() {
		_, err := ScriptVerifier(source)(context.Background(), fakeOutpoint(900), fmt.Sprintf("%064x", 901))
		done <- err
	}()
	<-source.started
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("verification err=%v, want overall deadline", err)
		}
		drained := spendVerificationWork.drainedChannel()
		close(source.release)
		<-drained
	case <-time.After(500 * time.Millisecond):
		close(source.release)
		<-done
		t.Fatal("stalling fetch held a verification slot past the overall deadline")
	}
	if slots := len(spendVerificationSlots); slots != 0 {
		t.Fatalf("verification slots still held=%d, want 0", slots)
	}
}
