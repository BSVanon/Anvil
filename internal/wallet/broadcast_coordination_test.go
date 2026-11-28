package wallet

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

func walletThreeTransactionChain(t *testing.T) (*transaction.Beef, []*transaction.Transaction) {
	t.Helper()
	lock, _ := script.NewFromHex("51")
	root := transaction.NewTransaction()
	root.Version = 1
	root.AddOutput(&transaction.TransactionOutput{Satoshis: 1000, LockingScript: lock})
	middle := transaction.NewTransaction()
	middle.Version = 1
	middle.AddInputFromTx(root, 0, nil)
	middle.AddOutput(&transaction.TransactionOutput{Satoshis: 900, LockingScript: lock})
	leaf := transaction.NewTransaction()
	leaf.Version = 1
	leaf.AddInputFromTx(middle, 0, nil)
	leaf.AddOutput(&transaction.TransactionOutput{Satoshis: 800, LockingScript: lock})
	beef, err := transaction.NewBeefFromTransaction(leaf)
	if err != nil {
		t.Fatal(err)
	}
	return beef, []*transaction.Transaction{root, middle, leaf}
}

func TestPostFromBEEFDependencyOrderAndGating(t *testing.T) {
	tests := []struct {
		name       string
		status     func(string, []*transaction.Transaction) string
		wantCalls  int
		wantErrors []bool
		ambiguous  bool
	}{
		{
			name: "refused middle gates descendant",
			status: func(txid string, chain []*transaction.Transaction) string {
				if txid == chain[1].TxID().String() {
					return "REJECTED"
				}
				return "SEEN_ON_NETWORK"
			},
			wantCalls: 2, wantErrors: []bool{false, true, true},
		},
		{
			name: "ambiguous ancestor keeps descendants sending",
			status: func(txid string, chain []*transaction.Transaction) string {
				if txid == chain[0].TxID().String() {
					return "STORED"
				}
				return "SEEN_ON_NETWORK"
			},
			wantCalls: 1, wantErrors: []bool{true, true, true}, ambiguous: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			beef, chain := walletThreeTransactionChain(t)
			var mu sync.Mutex
			var calls []string
			useWalletTestTransport(t, func(request *http.Request) (*http.Response, error) {
				raw, _ := io.ReadAll(request.Body)
				tx, err := transaction.NewTransactionFromBytes(raw)
				if err != nil {
					return nil, err
				}
				txid := tx.TxID().String()
				mu.Lock()
				calls = append(calls, txid)
				mu.Unlock()
				body, _ := json.Marshal(txrelay.ARCResponse{TxID: txid, Status: test.status(txid, chain)})
				return httpResponse(http.StatusOK, string(body)), nil
			})
			services := NewAnvilServices(nil, nil, txrelay.NewBroadcaster(
				txrelay.NewMempool(), txrelay.NewARCClient("http://dependency.test", ""), slog.Default(),
			))
			requested := []string{chain[2].TxID().String(), chain[1].TxID().String(), chain[0].TxID().String()}
			result, err := services.PostFromBEEF(context.Background(), beef, requested)
			if err != nil {
				t.Fatal(err)
			}
			if len(calls) != test.wantCalls || calls[0] != chain[0].TxID().String() {
				t.Fatalf("submission order=%v, want root first and %d calls", calls, test.wantCalls)
			}
			if test.wantCalls == 2 && calls[1] != chain[1].TxID().String() {
				t.Fatalf("submission order=%v, want root then middle", calls)
			}
			byID := make(map[string]wdk.PostedTxID)
			for _, posted := range result[0].PostedBEEFResult.TxIDResults {
				byID[posted.TxID] = posted
			}
			for i, tx := range chain {
				posted := byID[tx.TxID().String()]
				if test.wantErrors[i] != (posted.Result == wdk.PostedTxIDResultError) {
					t.Fatalf("chain[%d] result=%s error=%v", i, posted.Result, posted.Error)
				}
				if i > 0 && test.wantErrors[i] && test.ambiguous && posted.Error == nil {
					t.Fatalf("ambiguous descendant %d was made conclusive", i)
				}
			}
			if !test.ambiguous && byID[chain[2].TxID().String()].Error != nil {
				t.Fatal("descendant of refused middle must be conclusively failed")
			}
		})
	}
}

func TestPostFromBEEFIndependentTransactionsKeepCallerOrder(t *testing.T) {
	lock, _ := script.NewFromHex("51")
	txs := make([]*transaction.Transaction, 3)
	beef := transaction.NewBeef()
	for i := range txs {
		txs[i] = transaction.NewTransaction()
		txs[i].Version = uint32(i + 1)
		txs[i].AddOutput(&transaction.TransactionOutput{Satoshis: uint64(100 + i), LockingScript: lock})
		if _, err := beef.MergeTransaction(txs[i]); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{txs[2].TxID().String(), txs[0].TxID().String(), txs[1].TxID().String()}
	var calls []string
	useWalletTestTransport(t, func(request *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(request.Body)
		tx, err := transaction.NewTransactionFromBytes(raw)
		if err != nil {
			return nil, err
		}
		txid := tx.TxID().String()
		calls = append(calls, txid)
		return arcJSONAnswer(txid, "SEEN_ON_NETWORK")(request)
	})
	services := NewAnvilServices(nil, nil, txrelay.NewBroadcaster(
		txrelay.NewMempool(), txrelay.NewARCClient("http://independent.test", ""), slog.Default(),
	))
	if _, err := services.PostFromBEEF(context.Background(), beef, want); err != nil {
		t.Fatal(err)
	}
	if strings.Join(calls, ",") != strings.Join(want, ",") {
		t.Fatalf("submission order=%v, want caller order %v", calls, want)
	}
}

func TestPostFromBEEFConcurrentPostsShareOneAnswer(t *testing.T) {
	tx, beef := walletTestTransaction(t)
	var calls atomic.Int32
	started, release := make(chan struct{}, 1), make(chan struct{})
	useWalletTestTransport(t, func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		started <- struct{}{}
		<-release
		return arcJSONAnswer(tx.TxID().String(), "SEEN_ON_NETWORK")(nil)
	})
	services := NewAnvilServices(nil, nil, txrelay.NewBroadcaster(
		txrelay.NewMempool(), txrelay.NewARCClient("http://singleflight.test", ""), slog.Default(),
	))
	results := make(chan wdk.PostedTxID, 2)
	post := func() {
		result, _ := services.PostFromBEEF(context.Background(), beef, []string{tx.TxID().String()})
		results <- result[0].PostedBEEFResult.TxIDResults[0]
	}
	go post()
	<-started
	go post()
	time.Sleep(10 * time.Millisecond)
	close(release)
	for range 2 {
		if posted := <-results; posted.Result != wdk.PostedTxIDResultSuccess {
			t.Fatalf("shared result=%+v", posted)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("network calls=%d, want 1", calls.Load())
	}
}

func TestWalletBroadcastCoordinatorPanicReleasesWaiterAndRetry(t *testing.T) {
	coordinator := newWalletBroadcastCoordinator()
	const txid = "panic-coordinator-txid"
	entered := make(chan struct{})
	panicLeader := make(chan struct{})
	leaderRecovered := make(chan any, 1)
	var postCalls atomic.Int32

	go func() {
		defer func() { leaderRecovered <- recover() }()
		coordinator.do(txid, func() wdk.PostedTxID {
			postCalls.Add(1)
			close(entered)
			<-panicLeader
			panic("coordinator test panic")
		})
	}()
	<-entered

	waiterResult := make(chan wdk.PostedTxID, 1)
	go func() {
		waiterResult <- coordinator.do(txid, func() wdk.PostedTxID {
			postCalls.Add(1)
			return walletAcceptedResult(txid)
		})
	}()
	select {
	case result := <-waiterResult:
		t.Fatalf("waiter returned before leader exited: %+v", result)
	case <-time.After(10 * time.Millisecond):
	}
	close(panicLeader)

	if recovered := <-leaderRecovered; recovered == nil {
		t.Fatal("leader panic did not propagate")
	}
	select {
	case result := <-waiterResult:
		if result.TxID != txid || result.Result != wdk.PostedTxIDResultError || result.Error == nil {
			t.Fatalf("waiter result=%+v, want bound ambiguous result", result)
		}
	case <-time.After(time.Second):
		t.Fatal("waiter remained blocked after leader panic")
	}

	fresh := coordinator.do(txid, func() wdk.PostedTxID {
		postCalls.Add(1)
		return walletAcceptedResult(txid)
	})
	if fresh.Result != wdk.PostedTxIDResultSuccess || postCalls.Load() != 2 {
		t.Fatalf("fresh result=%+v post calls=%d, want success and 2", fresh, postCalls.Load())
	}
	coordinator.mu.Lock()
	inFlight := len(coordinator.inFlight)
	coordinator.mu.Unlock()
	if inFlight != 0 {
		t.Fatalf("in-flight calls=%d, want 0", inFlight)
	}
}

func TestPostFromBEEFStickyAcceptanceSkipsLaterRefusal(t *testing.T) {
	tx, beef := walletTestTransaction(t)
	var calls atomic.Int32
	useWalletTestTransport(t, func(*http.Request) (*http.Response, error) {
		status := "SEEN_ON_NETWORK"
		if calls.Add(1) > 1 {
			status = "REJECTED"
		}
		return arcJSONAnswer(tx.TxID().String(), status)(nil)
	})
	services := NewAnvilServices(nil, nil, txrelay.NewBroadcaster(
		txrelay.NewMempool(), txrelay.NewARCClient("http://sticky.test", ""), slog.Default(),
	))
	for range 2 {
		result, err := services.PostFromBEEF(context.Background(), beef, []string{tx.TxID().String()})
		if err != nil || result[0].PostedBEEFResult.TxIDResults[0].Result != wdk.PostedTxIDResultSuccess {
			t.Fatalf("sticky result=%+v error=%v", result, err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("sticky acceptance made %d network calls, want 1", calls.Load())
	}
}

func TestWalletBroadcastBoundedSetEvictsOldest(t *testing.T) {
	set := newBoundedTxIDSet(2)
	set.add("first")
	set.add("second")
	set.add("third")
	if set.contains("first") || !set.contains("second") || !set.contains("third") || len(set.entries) != 2 {
		t.Fatalf("bounded set entries=%v order=%v", set.entries, set.order)
	}
}

func TestBoundedTxIDDetailsDeleteRemovesOrderEntry(t *testing.T) {
	details := newBoundedTxIDDetails(3)
	details.put("target", "old refusal")
	details.put("second", "second refusal")
	details.delete("target")
	details.put("target", "new refusal")
	details.put("third", "third refusal")
	if got := details.get("target"); got != "new refusal" {
		t.Fatalf("reinserted refusal detail=%q, want %q", got, "new refusal")
	}
}

func TestAmbiguousWalletResultLogsOncePerTxID(t *testing.T) {
	tx, beef := walletTestTransaction(t)
	useWalletTestTransport(t, arcJSONAnswer(tx.TxID().String(), "STORED"))
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	services := NewAnvilServices(nil, nil, txrelay.NewBroadcaster(
		txrelay.NewMempool(), txrelay.NewARCClient("http://log-once.test", ""), logger,
	), logger)
	for range 2 {
		_, _ = services.PostFromBEEF(context.Background(), beef, []string{tx.TxID().String()})
	}
	if count := strings.Count(logs.String(), "wallet transaction is still waiting"); count != 1 {
		t.Fatalf("ambiguous warning count=%d logs=%q", count, logs.String())
	}
}
