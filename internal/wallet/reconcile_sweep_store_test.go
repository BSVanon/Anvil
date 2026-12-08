package wallet

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/script"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// createLabelledAction creates and signs a 1000-satoshi action with this
// description and labels on a real toolbox wallet, sent or held as nosend,
// and returns its wallet row id and its status.
func createLabelledAction(t *testing.T, nw *NodeWallet, description string, labels []string, noSend bool) (uint, wdk.TxStatus) {
	t.Helper()
	ctx := context.Background()
	lock, _ := script.NewFromHex("76a9140000000000000000000000000000000000000000ac")
	acceptDelayed := false
	created, err := nw.inner.CreateAction(ctx, sdk.CreateActionArgs{
		Description: description,
		Labels:      labels,
		Outputs: []sdk.CreateActionOutput{{
			LockingScript: []byte(*lock), Satoshis: 1000, OutputDescription: "test payment",
		}},
		Options: &sdk.CreateActionOptions{AcceptDelayedBroadcast: &acceptDelayed, NoSend: &noSend},
	}, "anvil")
	if err != nil {
		t.Fatal(err)
	}
	txid := ""
	if created.Txid != [32]byte{} {
		txid = created.Txid.String()
	}
	if created.SignableTransaction != nil {
		signed, err := nw.inner.SignAction(ctx, sdk.SignActionArgs{
			Reference: created.SignableTransaction.Reference,
			Options:   &sdk.SignActionOptions{AcceptDelayedBroadcast: &acceptDelayed, NoSend: &noSend},
		}, "anvil")
		if err != nil {
			t.Fatal(err)
		}
		txid = signed.Txid.String()
	}
	rows, err := nw.storage.(*storage.Provider).TransactionEntity().Read().TxID().Equals(txid).Find(ctx)
	if err != nil || len(rows) != 1 {
		t.Fatalf("wallet row of %q: %d rows, %v", description, len(rows), err)
	}
	return rows[0].ID, rows[0].Status
}

// TestReconcileSweepQueriesOnARealWallet runs OldestSweep and NewerSweep, the
// reads behind the re-post's newer-sweep check (R-F), against a real toolbox
// wallet: the description must match exactly (a coin's vout 1 is not its
// vout 10), only rows with the sweep label count, and a newer sweep blocks
// only while it is younger than the cut-off, pending or not.
func TestReconcileSweepQueriesOnARealWallet(t *testing.T) {
	ctx := context.Background()
	nw, _ := newStorageBroadcastWallet(t)
	fundStorageWallet(t, nw)
	store := providerReconcileStore{provider: nw.provider}
	coin := strings.Repeat("ab", 32)
	d1, d10 := sweepDescription(coin, 1), sweepDescription(coin, 10)
	sweep := []string{sweepLabel}
	past, future := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)

	if _, status := createLabelledAction(t, nw, d10, sweep, false); !inReconcileScope(status) {
		t.Fatalf("a sent sweep is %s, want pending", status)
	}
	if oldest, err := store.OldestSweep(ctx, d1); err != nil || oldest != nil {
		t.Fatalf("vout 1's oldest sweep = %+v, %v; vout 10's sweep must not match", oldest, err)
	}
	if newer, err := store.NewerSweep(ctx, d1, 0, past); err != nil || newer {
		t.Fatalf("vout 1's newer sweep = %v, %v; vout 10's sweep must not match", newer, err)
	}

	a, _ := createLabelledAction(t, nw, d1, sweep, false)
	b, _ := createLabelledAction(t, nw, d1, sweep, false)
	if oldest, err := store.OldestSweep(ctx, d1); err != nil || oldest == nil || oldest.ID != a {
		t.Fatalf("oldest sweep = %+v, %v; want row %d", oldest, err, a)
	}
	if newer, err := store.NewerSweep(ctx, d1, a, future); err != nil || newer {
		t.Fatalf("a pending newer sweep older than the cut-off must not block: %v, %v", newer, err)
	}
	if newer, err := store.NewerSweep(ctx, d1, a, past); err != nil || !newer {
		t.Fatalf("a pending newer sweep younger than the cut-off must block: %v, %v", newer, err)
	}
	if newer, err := store.NewerSweep(ctx, d1, b, past); err != nil || newer {
		t.Fatalf("nothing is newer than the newest sweep: %v, %v", newer, err)
	}

	c, status := createLabelledAction(t, nw, d1, sweep, true)
	if inReconcileScope(status) {
		t.Fatalf("a nosend sweep is %s, want one outside the pending scope", status)
	}
	if newer, err := store.NewerSweep(ctx, d1, b, future); err != nil || newer {
		t.Fatalf("a newer sweep neither pending nor young must not block: %v, %v", newer, err)
	}
	if newer, err := store.NewerSweep(ctx, d1, b, past); err != nil || !newer {
		t.Fatalf("a newer sweep younger than the cut-off must block: %v, %v", newer, err)
	}

	if _, status := createLabelledAction(t, nw, d1, nil, true); inReconcileScope(status) {
		t.Fatalf("the unlabelled action is %s", status)
	}
	if newer, err := store.NewerSweep(ctx, d1, c, past); err != nil || newer {
		t.Fatalf("an action without the sweep label must not count as a sweep: %v, %v", newer, err)
	}
	if oldest, err := store.OldestSweep(ctx, d1); err != nil || oldest == nil || oldest.ID != a {
		t.Fatalf("oldest sweep = %+v, %v; want row %d still", oldest, err, a)
	}
}
