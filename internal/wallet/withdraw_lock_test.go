package wallet

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

// holdingBroadcast answers every broadcast as seen on the network, but only
// once released (or after five seconds); started closes at the first send,
// and sends counts the sends.
func holdingBroadcast(t *testing.T) (started, release chan struct{}, sends *atomic.Int32) {
	t.Helper()
	started, release, sends = make(chan struct{}), make(chan struct{}), &atomic.Int32{}
	var once sync.Once
	useWalletTestTransport(t, func(request *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			return nil, err
		}
		tx, err := transaction.NewTransactionFromBytes(body)
		if err != nil {
			return nil, err
		}
		sends.Add(1)
		once.Do(func() { close(started) })
		select {
		case <-release:
		case <-time.After(5 * time.Second):
		}
		response, _ := json.Marshal(txrelay.ARCResponse{TxID: tx.TxID().String(), Status: "SEEN_ON_NETWORK"})
		return httpResponse(http.StatusOK, string(response)), nil
	})
	return started, release, sends
}

// A withdrawal's send runs outside the pots lock: a gate insertion made while
// the send is held by a slow broadcaster lands at once, and the withdrawal
// still completes.
func TestWithdrawSendDoesNotBlockGateInsertion(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	ctx := context.Background()
	fundEarningsWallet(t, nw)
	record, lock := liveDerivedPaymentScript(t, nw, "paid-during-withdrawal-send")
	payment := newScannerPaymentFixture(t, nw, lock, 5000)
	started, release, _ := holdingBroadcast(t)

	withdrawDone := make(chan error, 1)
	go func() {
		_, err := nw.Withdraw(ctx, WithdrawRequest{Address: withdrawTestAddress(t)})
		withdrawDone <- err
	}()
	<-started // the withdrawal is signed; its send is in flight

	insertDone := make(chan error, 1)
	go func() {
		insertDone <- InternalizeEarnings(ctx, nw.Wallet(), payment.beef, 0, EarningsDerivation{
			Protocol: record.Protocol, KeyID: record.KeyID, Counterparty: record.Counterparty,
		}, "Direct payment", nil, "anvil-scanner")
	}()
	select {
	case err := <-insertDone:
		if err != nil {
			close(release)
			t.Fatalf("gate insertion during a withdrawal's send: %v", err)
		}
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("a gate insertion waited on a withdrawal's send")
	}
	close(release)
	if err := <-withdrawDone; err != nil {
		t.Fatalf("withdrawal: %v", err)
	}
	earnings, err := ListAllOutputs(ctx, nw.inner, sdk.ListOutputsArgs{Basket: EarningsBasket}, "anvil-scanner")
	if err != nil || len(earnings.Outputs) != 1 || earnings.Outputs[0].Satoshis != 5000 {
		t.Fatalf("earnings after both = %+v error=%v, want only the 5000-sat payment (the funded earning withdrawn)", earnings, err)
	}
}

// Withdrawals run one at a time: while one withdrawal's send is held, a second
// withdrawal of another earning does not reach its own send; it follows once
// the first has finished, and both earnings are withdrawn.
func TestWithdrawalsRunOneAtATime(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	ctx := context.Background()
	fundEarningsWallet(t, nw)
	fundEarningsWallet(t, nw)
	started, release, sends := holdingBroadcast(t)

	done := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := nw.Withdraw(ctx, WithdrawRequest{Address: withdrawTestAddress(t)})
			done <- err
		}()
	}
	<-started
	time.Sleep(300 * time.Millisecond) // time enough for an unserialized second withdrawal to send
	if n := sends.Load(); n != 1 {
		close(release)
		t.Fatalf("sends while the first withdrawal is in flight = %d, want 1", n)
	}
	close(release)
	for range 2 {
		if err := <-done; err != nil {
			t.Fatalf("withdrawal: %v", err)
		}
	}
	if n := sends.Load(); n != 2 {
		t.Fatalf("sends after both withdrawals = %d, want 2", n)
	}
	earnings, err := ListAllOutputs(ctx, nw.inner, sdk.ListOutputsArgs{Basket: EarningsBasket}, "anvil-scanner")
	if err != nil || len(earnings.Outputs) != 0 {
		t.Fatalf("earnings after both withdrawals = %+v error=%v, want empty", earnings, err)
	}
}
