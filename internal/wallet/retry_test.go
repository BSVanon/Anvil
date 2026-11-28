package wallet

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

type retrySenderFake struct {
	calls chan time.Duration
}

type panicOnceRetrySender struct {
	calls    atomic.Int32
	survived chan struct{}
}

type observerPanicRetrySender struct {
	services *AnvilServices
	beef     *transaction.Beef
	txid     string
	entered  chan struct{}
	once     sync.Once
}

func (s *observerPanicRetrySender) SendWaitingTransactions(ctx context.Context, _ time.Duration) (*wdk.ProcessActionResult, error) {
	s.once.Do(func() { close(s.entered) })
	_, err := s.services.PostFromBEEF(ctx, s.beef, []string{s.txid})
	return nil, err
}

func (f *panicOnceRetrySender) SendWaitingTransactions(context.Context, time.Duration) (*wdk.ProcessActionResult, error) {
	if f.calls.Add(1) == 1 {
		panic("retry test panic")
	}
	select {
	case f.survived <- struct{}{}:
	default:
	}
	return nil, nil
}

func (f *retrySenderFake) SendWaitingTransactions(ctx context.Context, age time.Duration) (*wdk.ProcessActionResult, error) {
	select {
	case f.calls <- age:
		return nil, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestWaitingTransactionRetryProductionIntervals(t *testing.T) {
	if walletRetryInterval != 5*time.Minute {
		t.Fatalf("retry interval=%v, want 5m", walletRetryInterval)
	}
	if walletRetryMinimumAge != 2*time.Minute {
		t.Fatalf("retry minimum age=%v, want 2m", walletRetryMinimumAge)
	}
}

func TestWaitingTransactionRetryTicksAndStopsWithWallet(t *testing.T) {
	fake := &retrySenderFake{calls: make(chan time.Duration, 2)}
	nw := &NodeWallet{storage: fake, logger: slog.Default()}
	nw.startWaitingTransactionRetry(5*time.Millisecond, 7*time.Millisecond)

	select {
	case age := <-fake.calls:
		if age != 7*time.Millisecond {
			t.Fatalf("minimum age=%v, want 7ms", age)
		}
	case <-time.After(time.Second):
		t.Fatal("retry task did not tick")
	}

	nw.Close()
	select {
	case <-fake.calls:
		t.Fatal("retry task ticked after wallet close")
	case <-time.After(20 * time.Millisecond):
	}
}

func TestNewStartsWaitingTransactionRetry(t *testing.T) {
	nw := testWallet(t)
	if nw.retryStop == nil || nw.retryDone == nil || nw.storage == nil {
		t.Fatal("New did not start the waiting-transaction retry task")
	}
}

func TestWaitingTransactionRetryRecoversPerTickAndContinues(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	fake := &panicOnceRetrySender{survived: make(chan struct{}, 1)}
	nw := &NodeWallet{storage: fake, logger: logger}
	nw.startWaitingTransactionRetry(2*time.Millisecond, time.Millisecond)

	select {
	case <-fake.survived:
	case <-time.After(time.Second):
		t.Fatal("retry loop did not survive a panicking tick")
	}
	nw.Close()
	select {
	case <-nw.retryDone:
	default:
		t.Fatal("retryDone was not closed during shutdown")
	}
	if count := strings.Count(logs.String(), "wallet retry of waiting transactions panicked"); count != 1 {
		t.Fatalf("panic log count=%d logs=%q", count, logs.String())
	}
	if len(logs.String()) > walletRetryStackLimit+1000 {
		t.Fatalf("panic log was not bounded: %d bytes", len(logs.String()))
	}
}

func TestPostFromBEEFPanickingObserverReturnsAmbiguousAndRetryStops(t *testing.T) {
	tx, beef := walletTestTransaction(t)
	txid := tx.TxID().String()
	useWalletTestTransport(t, arcJSONAnswer(txid, "STORED"))
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	broadcaster := txrelay.NewBroadcaster(
		txrelay.NewMempool(), txrelay.NewARCClient("http://panic-test.invalid", ""), logger,
	)
	broadcaster.SetObserver(func(*transaction.Transaction, []byte) { panic("observer test panic") })
	services := NewAnvilServices(nil, nil, broadcaster, logger)

	result, err := services.PostFromBEEF(context.Background(), beef, []string{txid})
	if err != nil {
		t.Fatal(err)
	}
	posted := result[0].PostedBEEFResult.TxIDResults[0]
	if posted.TxID != txid || posted.Result != wdk.PostedTxIDResultError || posted.Error == nil {
		t.Fatalf("panicking observer result=%+v, want bound ambiguous result", posted)
	}
	if count := strings.Count(logs.String(), "wallet transaction post panicked"); count != 1 {
		t.Fatalf("post panic log count=%d logs=%q", count, logs.String())
	}

	sender := &observerPanicRetrySender{
		services: services, beef: beef, txid: txid, entered: make(chan struct{}),
	}
	nw := &NodeWallet{storage: sender, logger: logger}
	nw.startWaitingTransactionRetry(time.Millisecond, 0)
	select {
	case <-sender.entered:
	case <-time.After(time.Second):
		t.Fatal("retry did not enter the same-txid post")
	}
	nw.retryStop()
	select {
	case <-nw.retryDone:
	case <-time.After(time.Second):
		t.Fatal("retryDone did not close after observer panic")
	}
}

func TestPostFromBEEFStickyAdmissionPanicKeepsAcceptance(t *testing.T) {
	tx, beef := walletTestTransaction(t)
	txid := tx.TxID().String()
	useWalletTestTransport(t, arcJSONAnswer(txid, "STORED"))
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	broadcaster := txrelay.NewBroadcaster(
		txrelay.NewMempool(), txrelay.NewARCClient("http://panic-test.invalid", ""), logger,
	)
	broadcaster.SetObserver(func(*transaction.Transaction, []byte) { panic("observer test panic") })
	services := NewAnvilServices(nil, nil, broadcaster, logger)
	services.broadcasts.recordAccepted(txid)

	result, err := services.PostFromBEEF(context.Background(), beef, []string{txid})
	if err != nil {
		t.Fatal(err)
	}
	posted := result[0].PostedBEEFResult.TxIDResults[0]
	if posted.TxID != txid || posted.Result != wdk.PostedTxIDResultSuccess {
		t.Fatalf("sticky admission panic result=%+v, want the recorded acceptance", posted)
	}
	if count := strings.Count(logs.String(), "wallet transaction post panicked"); count != 1 {
		t.Fatalf("post panic log count=%d logs=%q", count, logs.String())
	}
}
