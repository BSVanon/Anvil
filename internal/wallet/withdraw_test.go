package wallet

import (
	"context"
	"strings"
	"sync"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

func TestAutonomousCreateActionNeverSpendsEarnings(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	defaultTxID := fundStorageWallet(t, nw)
	earningsTxID := fundEarningsWallet(t, nw)
	lock, _ := script.NewFromHex("76a9140000000000000000000000000000000000000000ac")
	created, err := nw.inner.CreateAction(context.Background(), sdk.CreateActionArgs{
		Description: "ordinary autonomous action",
		Outputs: []sdk.CreateActionOutput{{
			LockingScript: []byte(*lock), Satoshis: 1000, OutputDescription: "ordinary output",
		}},
	}, "ordinary-action")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := transaction.NewTransactionFromBEEF(created.Tx)
	if err != nil {
		t.Fatal(err)
	}
	sawDefault := false
	for _, input := range tx.Inputs {
		if input.SourceTXID == nil {
			continue
		}
		source := input.SourceTXID.String()
		if source == earningsTxID {
			t.Fatalf("ordinary action spent earnings outpoint %s:%d", source, input.SourceTxOutIndex)
		}
		if source == defaultTxID {
			sawDefault = true
		}
	}
	if !sawDefault {
		t.Fatal("ordinary action did not spend the seeded default output")
	}
	remaining, err := nw.inner.ListOutputs(context.Background(), sdk.ListOutputsArgs{Basket: EarningsBasket}, "ordinary-action")
	if err != nil || len(remaining.Outputs) != 1 {
		t.Fatalf("earnings pot changed: count=%d error=%v", len(remaining.Outputs), err)
	}
}

func TestWithdrawSpendsOneEarningWithoutChange(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	fundEarningsWallet(t, nw)
	fundEarningsWallet(t, nw)

	destinationKey, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	destination, err := script.NewAddressFromPublicKey(destinationKey.PubKey(), true)
	if err != nil {
		t.Fatal(err)
	}

	result, err := nw.Withdraw(context.Background(), WithdrawRequest{Address: destination.AddressString})
	if err != nil {
		t.Fatal(err)
	}
	if result.Destination != destination.AddressString {
		t.Fatalf("destination=%q, want %q", result.Destination, destination.AddressString)
	}
	if result.Satoshis+result.FeeSatoshis != storageTestFunding {
		t.Fatalf("amount %d + fee %d != isolated input %d", result.Satoshis, result.FeeSatoshis, storageTestFunding)
	}

	remaining, err := nw.inner.ListOutputs(context.Background(), sdk.ListOutputsArgs{Basket: EarningsBasket}, withdrawOriginator)
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining.Outputs) != 1 {
		t.Fatalf("earnings outputs after one withdrawal=%d, want 1", len(remaining.Outputs))
	}
	defaults, err := nw.inner.ListOutputs(context.Background(), sdk.ListOutputsArgs{Basket: "default"}, withdrawOriginator)
	if err != nil {
		t.Fatal(err)
	}
	if len(defaults.Outputs) != 0 {
		t.Fatalf("withdrawal created %d default/change outputs", len(defaults.Outputs))
	}
}

func TestWithdrawDerivesFreshDestinationForOperatorKey(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	fundEarningsWallet(t, nw)
	fundEarningsWallet(t, nw)
	operatorKey, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	publicKey := operatorKey.PubKey().ToDERHex()
	first, err := nw.Withdraw(context.Background(), WithdrawRequest{PublicKey: publicKey})
	if err != nil {
		t.Fatal(err)
	}
	second, err := nw.Withdraw(context.Background(), WithdrawRequest{PublicKey: publicKey})
	if err != nil {
		t.Fatal(err)
	}
	if first.Destination == second.Destination {
		t.Fatalf("operator-key withdrawals reused destination %q", first.Destination)
	}
}

func TestConcurrentWithdrawCannotDoubleSendOneEarning(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	fundEarningsWallet(t, nw)
	destinationKey, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	destination, err := script.NewAddressFromPublicKey(destinationKey.PubKey(), true)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errorsSeen := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, withdrawErr := nw.Withdraw(context.Background(), WithdrawRequest{Address: destination.AddressString})
			errorsSeen <- withdrawErr
		}()
	}
	wg.Wait()
	close(errorsSeen)
	succeeded := 0
	for withdrawErr := range errorsSeen {
		if withdrawErr == nil {
			succeeded++
		}
	}
	if succeeded != 1 {
		t.Fatalf("successful withdrawals=%d, want exactly one", succeeded)
	}
}

func TestWithdrawRejectsFeeAndDustBeforeReservingEarning(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	fundStorageBasketAmount(t, nw, EarningsBasket, 1)
	destinationKey, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	destination, err := script.NewAddressFromPublicKey(destinationKey.PubKey(), true)
	if err != nil {
		t.Fatal(err)
	}
	_, err = nw.Withdraw(context.Background(), WithdrawRequest{Address: destination.AddressString})
	if err == nil || !strings.Contains(err.Error(), "fee and dust") {
		t.Fatalf("tiny withdrawal error=%v, want fee/dust refusal", err)
	}
	remaining, listErr := nw.inner.ListOutputs(context.Background(), sdk.ListOutputsArgs{Basket: EarningsBasket}, withdrawOriginator)
	if listErr != nil || len(remaining.Outputs) != 1 || remaining.Outputs[0].Satoshis != 1 {
		t.Fatalf("tiny earning was reserved or lost: outputs=%+v error=%v", remaining.Outputs, listErr)
	}
}

func TestWithdrawRejectsNonMainnetAndChecksumBeforeFunds(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	for name, address := range map[string]string{
		"testnet":      "mipcBbFg9gMiCh81Kj8tqqdgoZub1ZJRfn",
		"bad checksum": "1BoatSLRHtKNngkdXEeobR76b53LETtpyX",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := nw.Withdraw(context.Background(), WithdrawRequest{Address: address})
			if err == nil || !strings.Contains(err.Error(), "address") {
				t.Fatalf("Withdraw(%q) error=%v, want address rejection", address, err)
			}
		})
	}
}
