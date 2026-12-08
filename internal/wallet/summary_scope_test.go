package wallet

import (
	"context"
	"fmt"
	"testing"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// The summary counts and sums only the node wallet's own user: another user's
// transactions and outputs in the same storage are not in it.
func TestSummaryIsScopedToTheWalletUser(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	fundStorageWallet(t, nw)
	ctx := context.Background()
	before, err := nw.Summary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	other, err := nw.provider.FindOrInsertUser(ctx, "02"+fmt.Sprintf("%064x", 7))
	if err != nil {
		t.Fatal(err)
	}
	txid := fmt.Sprintf("%064x", 99)
	if err := nw.provider.TransactionEntity().Create(ctx, &entity.Transaction{
		UserID: other.User.UserID, Status: wdk.TxStatusCompleted, Reference: "other", Satoshis: 5,
		Description: "other", Version: 1, TxID: &txid,
	}); err != nil {
		t.Fatal(err)
	}
	rows, err := nw.provider.TransactionEntity().Read().TxID().Equals(txid).Find(ctx)
	if err != nil || len(rows) != 1 {
		t.Fatalf("other user's transaction: %d rows, %v", len(rows), err)
	}
	b := wdk.BasketNameForChange
	if err := nw.provider.OutputsEntity().Create(ctx, &entity.Output{
		UserID: other.User.UserID, TransactionID: rows[0].ID, Satoshis: 777, TxID: &txid, TxStatus: wdk.TxStatusCompleted,
		LockingScript: []byte{0x51}, BasketName: &b, Spendable: true, Type: "custom",
	}); err != nil {
		t.Fatal(err)
	}
	after, err := nw.Summary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if after.Balances["default"] != before.Balances["default"] || after.Transactions["completed"] != before.Transactions["completed"] {
		t.Fatalf("another user's rows leaked into the summary: before %+v after %+v", before, after)
	}
}

// A basket larger than the pages one balance may read is returned as a lower
// bound and named in Partial; one that fits is exact.
func TestSummaryBasketBeyondThePageCapIsPartial(t *testing.T) {
	oldSize, oldPages := summaryPageSize, summaryMaxPages
	summaryPageSize, summaryMaxPages = 10, 2
	t.Cleanup(func() { summaryPageSize, summaryMaxPages = oldSize, oldPages })
	nw, _ := newStorageBroadcastWallet(t)
	fundStorageWallet(t, nw)
	seedSpendable(t, nw, BondBasket, 25)
	seedSpendable(t, nw, EarningsBasket, 15)
	got, err := nw.Summary(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got.Balances[BondBasket] != 20 || len(got.Partial) != 1 || got.Partial[0] != BondBasket {
		t.Fatalf("bond %d partial %v, want 20 and [bond]", got.Balances[BondBasket], got.Partial)
	}
	if got.Balances[EarningsBasket] != 15 {
		t.Fatalf("earnings %d, want 15 exact", got.Balances[EarningsBasket])
	}
}
