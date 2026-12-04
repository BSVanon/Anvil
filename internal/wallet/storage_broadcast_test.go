package wallet

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/brc29"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
	wdkprimitives "github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk/primitives"
)

const (
	storageAnswerAccepted int32 = iota
	storageAnswerRefused
	storageAnswerAmbiguous
	storageAnswerCanceled
)

const storageTestFunding = uint64(100_000)

type notifyingWaitingSender struct {
	inner waitingTransactionSender
	done  chan error
}

func (s *notifyingWaitingSender) SendWaitingTransactions(ctx context.Context, age time.Duration) (*wdk.ProcessActionResult, error) {
	result, err := s.inner.SendWaitingTransactions(ctx, age)
	select {
	case s.done <- err:
	default:
	}
	return result, err
}

func newStorageBroadcastWallet(t *testing.T) (*NodeWallet, *atomic.Int32) {
	t.Helper()
	nw, _, state := newRestartableStorageBroadcastWallet(t)
	return nw, state
}

func newRestartableStorageBroadcastWallet(t *testing.T) (*NodeWallet, func() *NodeWallet, *atomic.Int32) {
	t.Helper()
	state := &atomic.Int32{}
	useWalletTestTransport(t, func(request *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			return nil, err
		}
		tx, err := transaction.NewTransactionFromBytes(body)
		if err != nil {
			return nil, err
		}
		txid := tx.TxID().String()
		switch state.Load() {
		case storageAnswerCanceled:
			return nil, context.Canceled
		case storageAnswerRefused:
			response, _ := json.Marshal(txrelay.ARCResponse{TxID: txid, Status: "REJECTED"})
			return httpResponse(http.StatusOK, string(response)), nil
		case storageAnswerAmbiguous:
			response, _ := json.Marshal(txrelay.ARCResponse{TxID: txid, Status: "STORED"})
			return httpResponse(http.StatusOK, string(response)), nil
		default:
			response, _ := json.Marshal(txrelay.ARCResponse{TxID: txid, Status: "SEEN_ON_NETWORK"})
			return httpResponse(http.StatusOK, string(response)), nil
		}
	})

	infra, dataDir := newTestInfra(t), t.TempDir()
	open := func() *NodeWallet {
		arc := txrelay.NewARCClient("http://wallet-storage-broadcaster.test", "")
		broadcaster := txrelay.NewBroadcaster(txrelay.NewMempool(), arc, slog.Default())
		nw, err := New(testWIF, dataDir, infra.hs, infra.ps, broadcaster, arc, slog.Default())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(nw.Close)
		return nw
	}
	return open(), open, state
}

func fundStorageWallet(t *testing.T, nw *NodeWallet) string {
	return fundStorageBasketWallet(t, nw, wdk.BasketNameForChange)
}

func fundEarningsWallet(t *testing.T, nw *NodeWallet) string {
	return fundStorageBasketWallet(t, nw, EarningsBasket)
}

func fundStorageBasketWallet(t *testing.T, nw *NodeWallet, basket string) string {
	return fundStorageBasketAmount(t, nw, basket, storageTestFunding)
}

func fundStorageBasketAmount(t *testing.T, nw *NodeWallet, basket string, amount uint64) string {
	t.Helper()
	ctx := context.Background()
	provider := nw.storage.(*storage.Provider)
	if _, err := nw.inner.ListOutputs(ctx, sdk.ListOutputsArgs{Basket: basket}, "anvil"); err != nil {
		t.Fatal(err)
	}
	users, err := provider.UserEntity().Read().Find(ctx)
	if err != nil || len(users) != 1 {
		t.Fatalf("find wallet user: count=%d error=%v", len(users), err)
	}
	recipient, err := nw.inner.GetPublicKey(ctx, sdk.GetPublicKeyArgs{IdentityKey: true}, "anvil")
	if err != nil {
		t.Fatal(err)
	}
	senderPrivate, senderPublic := sdk.AnyoneKey()
	prefix, suffix := make([]byte, 8), make([]byte, 8)
	if _, err := rand.Read(prefix); err != nil {
		t.Fatal(err)
	}
	if _, err := rand.Read(suffix); err != nil {
		t.Fatal(err)
	}
	keyID := brc29.KeyID{
		DerivationPrefix: base64.StdEncoding.EncodeToString(prefix),
		DerivationSuffix: base64.StdEncoding.EncodeToString(suffix),
	}
	lock, err := brc29.LockForCounterparty(senderPrivate, keyID, recipient.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	anyoneCanSpend := &script.Script{0x51}
	source := transaction.NewTransaction()
	source.Version = 1
	source.AddOutput(&transaction.TransactionOutput{Satoshis: amount + 1, LockingScript: anyoneCanSpend})
	source.MerklePath = transaction.NewMerklePath(1, [][]*transaction.PathElement{{
		{Offset: 0, Hash: source.TxID()},
	}})

	tx := transaction.NewTransaction()
	tx.Version = 1
	tx.AddInputFromTx(source, 0, nil)
	tx.Inputs[0].UnlockingScript = &script.Script{}
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: amount, LockingScript: lock})
	inputBEEF, err := tx.AtomicBEEF(false)
	if err != nil {
		t.Fatal(err)
	}
	txid := tx.TxID().String()
	reference := "wallet-storage-funding-" + txid
	transactionRecord := &entity.Transaction{
		UserID: users[0].ID, Status: wdk.TxStatusUnproven, Reference: reference,
		IsOutgoing: false, Satoshis: int64(amount), Description: "storage test funding",
		Version: tx.Version, LockTime: tx.LockTime, TxID: &txid, InputBEEF: inputBEEF,
	}
	if err := provider.TransactionEntity().Create(ctx, transactionRecord); err != nil {
		t.Fatal(err)
	}
	storedTransactions, err := provider.TransactionEntity().Read().TxID().Equals(txid).Find(ctx)
	if err != nil || len(storedTransactions) != 1 {
		t.Fatalf("find seeded transaction: count=%d error=%v", len(storedTransactions), err)
	}
	prefix64, suffix64 := keyID.DerivationPrefix, keyID.DerivationSuffix
	senderIdentity := senderPublic.ToDERHex()
	change := basket == wdk.BasketNameForChange
	var custom *string
	if basket == EarningsBasket {
		instructions, err := json.Marshal(EarningsDerivation{
			Protocol:     brc29.Protocol,
			KeyID:        prefix64 + " " + suffix64,
			Counterparty: senderIdentity,
		})
		if err != nil {
			t.Fatal(err)
		}
		encoded := string(instructions)
		custom = &encoded
	}
	output := &entity.Output{
		UserID: users[0].ID, TransactionID: storedTransactions[0].ID, Satoshis: int64(amount),
		TxID: &txid, TxStatus: wdk.TxStatusUnproven, Vout: 0, LockingScript: lock.Bytes(),
		DerivationPrefix: &prefix64, DerivationSuffix: &suffix64, BasketName: &basket, CustomInstructions: custom,
		Spendable: true, Change: change, Description: "storage test funding", ProvidedBy: string(wdk.ProvidedByStorage),
		Purpose: wdk.ChangePurpose, Type: string(wdk.OutputTypeP2PKH), SenderIdentityKey: &senderIdentity,
		UserUTXO: &entity.UserUTXO{
			UserID: users[0].ID, BasketName: basket, Satoshis: amount,
			EstimatedInputSize: 148, Status: wdk.UTXOStatusUnproven,
		},
	}
	if err := provider.OutputsEntity().Create(ctx, output); err != nil {
		t.Fatal(err)
	}
	tables, err := provider.Database.DB.Migrator().GetTables()
	if err != nil {
		t.Fatal(err)
	}
	knownTxTable := ""
	for _, table := range tables {
		if strings.Contains(table, "known") && strings.Contains(table, "tx") {
			knownTxTable = table
			break
		}
	}
	if knownTxTable == "" {
		t.Fatalf("known transaction table not found in %v", tables)
	}
	now := time.Now()
	if err := provider.Database.DB.Table(knownTxTable).Create(map[string]any{
		"tx_id": txid, "status": string(wdk.ProvenTxStatusUnmined), "was_broadcast": true,
		"raw_tx": tx.Bytes(), "input_beef": inputBEEF, "created_at": now, "updated_at": now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	return txid
}

func sendFromStorageWallet(t *testing.T, nw *NodeWallet) string {
	t.Helper()
	lock, _ := script.NewFromHex("76a9140000000000000000000000000000000000000000ac")
	acceptDelayed := false
	created, err := nw.inner.CreateAction(context.Background(), sdk.CreateActionArgs{
		Description: "wallet broadcaster storage transition",
		Outputs: []sdk.CreateActionOutput{{
			LockingScript: []byte(*lock), Satoshis: 1000, OutputDescription: "test payment",
		}},
		Options: &sdk.CreateActionOptions{AcceptDelayedBroadcast: &acceptDelayed},
	}, "anvil")
	if err != nil {
		transactions, findErr := nw.storage.(*storage.Provider).TransactionEntity().Read().IsOutgoing().Equals(true).Find(context.Background())
		if findErr != nil || len(transactions) != 1 || transactions[0].TxID == nil {
			t.Fatalf("create action error=%v; outgoing count=%d query error=%v", err, len(transactions), findErr)
		}
		return *transactions[0].TxID
	}
	if created.SignableTransaction == nil {
		return created.Txid.String()
	}
	signed, err := nw.inner.SignAction(context.Background(), sdk.SignActionArgs{
		Reference: created.SignableTransaction.Reference,
		Options:   &sdk.SignActionOptions{AcceptDelayedBroadcast: &acceptDelayed},
	}, "anvil")
	if err != nil {
		chain := ""
		for cause := err; cause != nil; cause = errors.Unwrap(cause) {
			chain += "\n  " + cause.Error()
		}
		t.Fatalf("sign action error chain:%s", chain)
	}
	return signed.Txid.String()
}

func storageTransactionStatus(t *testing.T, nw *NodeWallet, txid string) wdk.TxStatus {
	t.Helper()
	transactions, err := nw.storage.(*storage.Provider).TransactionEntity().Read().TxID().Equals(txid).Find(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(transactions) != 1 {
		t.Fatalf("found %d storage transactions for %s", len(transactions), txid)
	}
	return transactions[0].Status
}

func TestRealStorageBroadcastStateTransitionsAndRetry(t *testing.T) {
	tests := []struct {
		name   string
		answer int32
		want   wdk.TxStatus
	}{
		{name: "accepted", answer: storageAnswerAccepted, want: wdk.TxStatusUnproven},
		{name: "refused", answer: storageAnswerRefused, want: wdk.TxStatusFailed},
		{name: "ambiguous", answer: storageAnswerAmbiguous, want: wdk.TxStatusSending},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			nw, state := newStorageBroadcastWallet(t)
			fundingTxID := fundStorageWallet(t, nw)
			state.Store(test.answer)
			txid := sendFromStorageWallet(t, nw)
			if got := storageTransactionStatus(t, nw, txid); got != test.want {
				t.Fatalf("transaction status=%s, want %s", got, test.want)
			}

			if test.answer != storageAnswerAmbiguous {
				return
			}
			provider := nw.storage.(*storage.Provider)
			funding, err := provider.OutputsEntity().Read().TxID().Equals(fundingTxID).Find(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(funding) != 1 || funding[0].SpentBy == nil {
				t.Fatalf("ambiguous send input is not locked: %+v", funding)
			}

			nw.retryStop()
			<-nw.retryDone
			retryDone := make(chan error, 1)
			nw.storage = &notifyingWaitingSender{inner: provider, done: retryDone}
			state.Store(storageAnswerAccepted)
			nw.startWaitingTransactionRetry(5*time.Millisecond, -time.Minute)
			select {
			case err := <-retryDone:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("wallet retry task did not re-post the sending transaction")
			}
			transactions, err := provider.TransactionEntity().Read().TxID().Equals(txid).Find(context.Background())
			if err != nil || len(transactions) != 1 {
				t.Fatalf("find retried transaction: count=%d error=%v", len(transactions), err)
			}
			if got := transactions[0].Status; got != wdk.TxStatusUnproven {
				t.Fatalf("retried transaction status=%s, want unproven", got)
			}
		})
	}
}

func TestConcurrentLiveAndRetryShareAcceptedAnswer(t *testing.T) {
	nw, state := newStorageBroadcastWallet(t)
	fundingTxID := fundStorageWallet(t, nw)
	state.Store(storageAnswerAmbiguous)
	txid := sendFromStorageWallet(t, nw)
	if got := storageTransactionStatus(t, nw, txid); got != wdk.TxStatusSending {
		t.Fatalf("setup transaction status=%s, want sending", got)
	}

	var calls atomic.Int32
	started, release := make(chan struct{}, 1), make(chan struct{})
	useWalletTestTransport(t, func(request *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(request.Body)
		if err != nil {
			return nil, err
		}
		tx, err := transaction.NewTransactionFromBytes(raw)
		if err != nil {
			return nil, err
		}
		calls.Add(1)
		started <- struct{}{}
		<-release
		answer, _ := json.Marshal(txrelay.ARCResponse{TxID: tx.TxID().String(), Status: "SEEN_ON_NETWORK"})
		return httpResponse(http.StatusOK, string(answer)), nil
	})

	provider := nw.storage.(*storage.Provider)
	users, err := provider.UserEntity().Read().Find(context.Background())
	if err != nil || len(users) != 1 {
		t.Fatalf("find user: count=%d error=%v", len(users), err)
	}
	auth := wdk.AuthID{UserID: &users[0].ID}
	liveDone := make(chan error, 1)
	retryDone := make(chan error, 1)
	go func() {
		_, err := provider.ProcessAction(context.Background(), auth, wdk.ProcessActionArgs{
			IsSendWith: true,
			SendWith:   []wdkprimitives.TXIDHexString{wdkprimitives.TXIDHexString(txid)},
		})
		liveDone <- err
	}()
	<-started
	go func() {
		_, err := provider.SendWaitingTransactions(context.Background(), -time.Minute)
		retryDone <- err
	}()
	time.Sleep(10 * time.Millisecond)
	close(release)
	for _, done := range []chan error{liveDone, retryDone} {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("concurrent wallet post did not finish")
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("network calls=%d, want one shared post", calls.Load())
	}
	funding, err := provider.OutputsEntity().Read().TxID().Equals(fundingTxID).Find(context.Background())
	if err != nil || len(funding) != 1 {
		t.Fatalf("find funding output: count=%d error=%v", len(funding), err)
	}
	if got := storageTransactionStatus(t, nw, txid); got != wdk.TxStatusUnproven || funding[0].SpentBy == nil {
		t.Fatalf("shared acceptance not retained: status=%s input spentBy=%v", got, funding[0].SpentBy)
	}
}
