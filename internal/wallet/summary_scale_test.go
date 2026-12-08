package wallet

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// seedSerial makes every seeded transaction's txid and reference unique.
var seedSerial atomic.Int64

// seedSpendable adds n spendable 1-sat outputs to a basket, each owned by its
// own completed transaction, through the toolbox's entity API. It returns
// the wallet's user id.
func seedSpendable(t *testing.T, nw *NodeWallet, basket string, n int) int {
	t.Helper()
	ctx := context.Background()
	p := nw.provider
	users, err := p.UserEntity().Read().Find(ctx)
	if err != nil || len(users) != 1 {
		t.Fatalf("find wallet user: count=%d error=%v", len(users), err)
	}
	uid := users[0].ID
	before, err := p.TransactionEntity().Read().Find(ctx)
	if err != nil {
		t.Fatal(err)
	}
	known := make(map[uint]bool, len(before))
	for _, row := range before {
		known[row.ID] = true
	}
	for i := 0; i < n; i++ {
		serial := seedSerial.Add(1)
		txid := fmt.Sprintf("%064x", serial)
		err := p.TransactionEntity().Create(ctx, &entity.Transaction{
			UserID: uid, Status: wdk.TxStatusCompleted, Reference: fmt.Sprintf("scale-%d", serial),
			Satoshis: 1, Description: "scale", Version: 1, TxID: &txid,
		})
		if err != nil {
			t.Fatalf("seed transaction %d: %v", i, err)
		}
	}
	rows, err := p.TransactionEntity().Read().Find(ctx)
	if err != nil {
		t.Fatal(err)
	}
	made := 0
	for _, row := range rows {
		if known[row.ID] {
			continue
		}
		made++
		b := basket
		err := p.OutputsEntity().Create(ctx, &entity.Output{
			UserID: uid, TransactionID: row.ID, Satoshis: 1, TxID: row.TxID, TxStatus: wdk.TxStatusCompleted,
			LockingScript: []byte{0x51}, BasketName: &b, Spendable: true, Type: "custom",
		})
		if err != nil {
			t.Fatalf("seed output: %v", err)
		}
	}
	if made != n {
		t.Fatalf("seeded %d transactions, want %d", made, n)
	}
	return uid
}

// A wallet holding more spendable outputs than SQLite has bound variables
// (32766 in the bundled driver) still answers the summary, exactly.
func TestSummaryOfALargeBasket(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds 40000 transactions")
	}
	const n = 40_000
	nw, _ := newStorageBroadcastWallet(t)
	fundStorageWallet(t, nw)
	seedSpendable(t, nw, EarningsBasket, n)
	start := time.Now()
	got, err := nw.Summary(context.Background())
	t.Logf("summary of %d outputs from %d transactions took %s, error: %v", n, n, time.Since(start), err)
	if err != nil {
		t.Fatal(err)
	}
	if got.Balances[EarningsBasket] != n {
		t.Fatalf("earnings balance %d, want %d", got.Balances[EarningsBasket], n)
	}
}
