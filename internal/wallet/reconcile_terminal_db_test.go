package wallet

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// realWalletState is the real toolbox wallet's rows as JSON: transactions,
// known transactions, outputs and the fundable index, plus what the wallet
// itself answers for the default basket. The key-value table is left out:
// it is where the reconciler keeps its own state, the marks included.
func realWalletState(t *testing.T, nw *NodeWallet) map[string]string {
	t.Helper()
	ctx := context.Background()
	state := map[string]string{}
	put := func(name string, value any, err error) {
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		state[name] = string(raw)
	}
	txs, err := nw.provider.TransactionEntity().Read().Find(ctx)
	put("transactions", txs, err)
	known, err := nw.provider.KnownTxEntity().Read().Find(ctx)
	put("known", known, err)
	outputs, err := nw.provider.OutputsEntity().Read().Find(ctx)
	put("outputs", outputs, err)
	utxos, err := nw.provider.UserUTXOEntity().Read().Find(ctx)
	put("utxos", utxos, err)
	listed, err := nw.inner.ListOutputs(ctx, sdk.ListOutputsArgs{Basket: "default"}, "anvil")
	put("list_outputs", listed, err)
	return state
}

// TestReconcileTerminalMarkLeavesTheRealWalletUnchanged is items 2 and 7 on
// a real toolbox database: F, T1 (spending F) and T2 (spending T1's change)
// are failed by the toolbox with no dead record, F's coin verified unspent;
// G is a pending coin a source sees. Repair marks T1 and T2 terminal and
// nothing else: not F, whose evidence is upstream, and not G, a spendable
// coin. Every wallet row, the fundable index and the wallet's own output
// listing and balance are byte-identical before and after the marking and
// the passes that skip the marks.
func TestReconcileTerminalMarkLeavesTheRealWalletUnchanged(t *testing.T) {
	ctx := context.Background()
	p := newPhantomWallet(t)
	p.spends.unspent(p.fundingSource.key()) // no conflict: F stays unproven
	p.ev.set(p.G, arcSaid("SEEN_ON_NETWORK"))
	for _, txid := range []string{p.F, p.T1, p.T2} {
		if _, err := p.nw.provider.ProcessExternalTxStatusUpdate(ctx, wdk.BroadcastStatusEvent{
			TxID: txid, Status: reconcileStatusDoubleSpend, CompetingTxs: []string{p.R},
		}); err != nil {
			t.Fatal(err)
		}
		if got := p.status(t, txid); got != wdk.TxStatusFailed {
			t.Fatalf("%s is %s, want failed", txid, got)
		}
	}
	if got := p.status(t, p.G); got == wdk.TxStatusFailed {
		t.Fatal("G failed")
	}
	before := realWalletState(t, p.nw)
	r := p.reconciler(t)
	p.nw.SetStatusOverride(r.cache)
	for i := 0; i < 3; i++ {
		start := time.Now().Add(time.Duration(3*i) * time.Hour) // holds run out between passes
		r.now = func() time.Time { return start }
		r.backoff.now = r.now
		r.cycle(ctx)
	}
	snap := r.Snapshot()
	if snap.Totals.BackfillTerminalMarked != 2 || snap.Totals.BackfillTerminalSkipped != 4 {
		t.Fatalf("want T1 and T2 marked once and skipped twice: %+v", snap.Totals)
	}
	store := p.nw.reconcileStore()
	for txid, want := range map[string]bool{p.F: false, p.T1: true, p.T2: true, p.G: false} {
		mark, err := readTerminalMark(ctx, store, txid)
		if err != nil || (mark != nil) != want {
			t.Fatalf("%s: mark %+v (%v), want marked %t", txid, mark, err, want)
		}
	}
	after := realWalletState(t, p.nw)
	for name, value := range before {
		if after[name] != value {
			t.Fatalf("marking changed the wallet's %s:\nbefore %s\nafter  %s", name, value, after[name])
		}
	}
}
