package wallet

import (
	"context"
	"strings"
	"sync"
	"testing"

	anvilstorage "github.com/BSVanon/Anvil/internal/storage"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

func TestAutonomousCreateActionNeverSpendsEarnings(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	defer nw.Close()
	earningsTxID := fundEarningsWallet(t, nw)
	secondEarningsTxID := fundEarningsWallet(t, nw)
	bondTxID := fundStorageBasketWallet(t, nw, BondBasket)
	defaultTxID := fundStorageWallet(t, nw)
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
		if source == secondEarningsTxID {
			t.Fatalf("ordinary action spent second earnings outpoint %s:%d", source, input.SourceTxOutIndex)
		}
		if source == bondTxID {
			t.Fatalf("ordinary action spent bond outpoint %s:%d", source, input.SourceTxOutIndex)
		}
		if source == defaultTxID {
			sawDefault = true
		}
	}
	if !sawDefault {
		t.Fatal("ordinary action did not spend the seeded default output")
	}
	remaining, err := nw.inner.ListOutputs(context.Background(), sdk.ListOutputsArgs{Basket: EarningsBasket}, "ordinary-action")
	if err != nil || len(remaining.Outputs) != 2 {
		t.Fatalf("earnings pot changed: count=%d error=%v", len(remaining.Outputs), err)
	}
	bond, err := nw.inner.ListOutputs(context.Background(), sdk.ListOutputsArgs{Basket: BondBasket}, "ordinary-action")
	if err != nil || len(bond.Outputs) != 1 {
		t.Fatalf("bond pot changed: count=%d error=%v", len(bond.Outputs), err)
	}
}

func TestStorageAdvertNeverSpendsEarnings(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	defer nw.Close()
	earningsTxID := fundEarningsWallet(t, nw)
	secondEarningsTxID := fundEarningsWallet(t, nw)
	bondTxID := fundStorageBasketWallet(t, nw, BondBasket)
	defaultTxID := fundStorageWallet(t, nw)
	advertiser := anvilstorage.NewAdvertiser(nw.Wallet(), "https://storage.invalid", nil)
	advert, _, err := advertiser.Mint(context.Background(), anvilstorage.Object{
		ID: "isolated", Hash: strings.Repeat("0", 64), Size: 1, Expiry: 2_000_000_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := transaction.NewTransactionFromBEEF(advert.BEEF)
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
			t.Fatalf("storage advert spent earnings outpoint %s:%d", source, input.SourceTxOutIndex)
		}
		if source == secondEarningsTxID {
			t.Fatalf("storage advert spent second earnings outpoint %s:%d", source, input.SourceTxOutIndex)
		}
		if source == bondTxID {
			t.Fatalf("storage advert spent bond outpoint %s:%d", source, input.SourceTxOutIndex)
		}
		if source == defaultTxID {
			sawDefault = true
		}
	}
	if !sawDefault {
		t.Fatal("storage advert did not spend the seeded default output")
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
	for _, result := range []*WithdrawResult{first, second} {
		if result.DestinationDerivation == nil {
			t.Fatal("operator-key withdrawal omitted its public derivation data")
		}
		sender, err := ec.PublicKeyFromString(result.DestinationDerivation.SenderIdentityKey)
		if err != nil {
			t.Fatal(err)
		}
		derived, err := sdk.NewKeyDeriver(operatorKey).DerivePublicKey(
			result.DestinationDerivation.Protocol,
			result.DestinationDerivation.KeyID,
			sdk.Counterparty{Type: sdk.CounterpartyTypeOther, Counterparty: sender}, true,
		)
		if err != nil {
			t.Fatal(err)
		}
		address, err := script.NewAddressFromPublicKey(derived, true)
		if err != nil || address.AddressString != result.Destination {
			t.Fatalf("operator derivation address=%v error=%v, want %s", address, err, result.Destination)
		}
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

func TestWithdrawRecordSurvivesRestartAndPreventsResend(t *testing.T) {
	nw, reopen, answer := newRestartableStorageBroadcastWallet(t)
	fundingTxID := fundEarningsWallet(t, nw)
	destinationKey, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	destination, err := script.NewAddressFromPublicKey(destinationKey.PubKey(), true)
	if err != nil {
		t.Fatal(err)
	}
	answer.Store(storageAnswerCanceled)
	if _, err := nw.Withdraw(context.Background(), WithdrawRequest{Address: destination.AddressString}); err == nil {
		t.Fatal("withdrawal unexpectedly survived a canceled pre-acceptance broadcast")
	}
	nw.Close()

	restarted := reopen()
	recorded, err := restarted.inner.ListTransactions(context.Background(), wdk.ListTransactionsArgs{Limit: 10}, withdrawOriginator)
	if err != nil {
		t.Fatal(err)
	}
	var withdrawalTxIDs []string
	for _, tx := range recorded.Transactions {
		if tx.TxID != fundingTxID {
			withdrawalTxIDs = append(withdrawalTxIDs, tx.TxID)
		}
	}
	if len(withdrawalTxIDs) != 1 {
		t.Fatalf("durable withdrawals after pre-send restart=%v, want exactly one", withdrawalTxIDs)
	}

	answer.Store(storageAnswerAccepted)
	restarted.retryWaitingTransactions(context.Background(), 0)
	restarted.Close()
	restartedAfterSend := reopen()
	restartedAfterSend.retryWaitingTransactions(context.Background(), 0)
	recorded, err = restartedAfterSend.inner.ListTransactions(context.Background(), wdk.ListTransactionsArgs{
		TxIDs: withdrawalTxIDs, Limit: 10,
	}, withdrawOriginator)
	if err != nil || len(recorded.Transactions) != 1 || recorded.Transactions[0].Status != wdk.TxUpdateStatusBroadcasted {
		t.Fatalf("recorded withdrawal after send restart: transactions=%+v error=%v", recorded.Transactions, err)
	}
	if _, err := restartedAfterSend.Withdraw(context.Background(), WithdrawRequest{Address: destination.AddressString}); err == nil ||
		!strings.Contains(err.Error(), "earnings pot is empty") {
		t.Fatalf("restart withdrawal retry=%v, want empty pot refusal", err)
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
