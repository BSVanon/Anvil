package wallet

import (
	"context"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// knownRow is the toolbox's known-tx row for txid.
func (g *gateAWallet) knownRow(t *testing.T, txid string) *entity.KnownTx {
	t.Helper()
	rows, err := g.nw.provider.KnownTxEntity().Read().TxIDs(txid).Find(context.Background())
	if err != nil || len(rows) != 1 {
		t.Fatalf("known tx %s: %d rows, %v", txid, len(rows), err)
	}
	return rows[0]
}

// §6.1: the real sweep is completed with its proof stored, and every output
// (its change) is fundable in the mined tier.
func (g *gateAWallet) requireRealCompleted(t *testing.T) {
	t.Helper()
	if got := storageTransactionStatus(t, g.nw, g.real); got != wdk.TxStatusCompleted {
		t.Fatalf("real sweep is %s, want completed", got)
	}
	known := g.knownRow(t, g.real)
	if known.Status != wdk.ProvenTxStatusCompleted || len(known.MerklePath) == 0 || known.BlockHeight == nil {
		t.Fatalf("real sweep's known tx: status %s, proof %d bytes, height %v", known.Status, len(known.MerklePath), known.BlockHeight)
	}
	outputs := len(readKnownTx(t, g.nw, g.real).Outputs)
	fundable := fundableOf(t, g.nw, g.real)
	if len(fundable) != outputs {
		t.Fatalf("%d of the real sweep's %d outputs are fundable", len(fundable), outputs)
	}
	for op, row := range fundable {
		if row.Status != wdk.UTXOStatusMined || row.BasketName != wdk.BasketNameForChange {
			t.Fatalf("real output %s: tier %q, basket %q; want mined, default", op.key(), row.Status, row.BasketName)
		}
	}
}

// requireDead: txid is failed with a dead record rooted in the real sweep,
// whose ancestor is one of ancestors (none for a direct conflict) and is a
// parent of txid, and none of its outputs is fundable.
func (g *gateAWallet) requireDead(t *testing.T, txid string, ancestors []string) *DeadTxRecord {
	t.Helper()
	if got := storageTransactionStatus(t, g.nw, txid); got != wdk.TxStatusFailed {
		t.Fatalf("%s is %s, want failed", txid, got)
	}
	record, err := g.nw.ReadDeadRecord(context.Background(), txid)
	if err != nil || record == nil || record.Root != g.real {
		t.Fatalf("%s dead record %+v, %v; want root the real sweep", txid, record, err)
	}
	switch {
	case ancestors == nil && record.Ancestor != "":
		t.Fatalf("%s failed on a conflict, but its record names ancestor %s", txid, record.Ancestor)
	case ancestors != nil && !(inSet(record.Ancestor, ancestors) && g.spendsFrom(t, txid, record.Ancestor)):
		t.Fatalf("%s dead record ancestor %q is not one of its dead parents", txid, record.Ancestor)
	}
	if fundable := fundableOf(t, g.nw, txid); len(fundable) != 0 {
		t.Fatalf("%s is dead but %d of its outputs are fundable", txid, len(fundable))
	}
	return record
}

// §6.2: every phantom sweep failed as a double spend (row 5) of the coin the
// real sweep spent, with its change let go.
func (g *gateAWallet) requirePhantomSweepsDead(t *testing.T) {
	t.Helper()
	for _, txid := range g.phantoms {
		g.requireDead(t, txid, nil)
		if known := g.knownRow(t, txid); known.Status != wdk.ProvenTxStatusDoubleSpend {
			t.Fatalf("phantom %s known tx is %s, want doubleSpend", txid, known.Status)
		}
	}
}

// §6.3 and §6.4: every advert of the change chain, and each sending advert,
// failed as a dead descendant (row 6), with its change let go and its inputs
// still claimed. The refused adverts stay failed and hold nothing fundable.
func (g *gateAWallet) requireAdvertsDead(t *testing.T) {
	t.Helper()
	parents := append(append([]string{}, g.phantoms...), g.adverts...)
	for _, txid := range append(append([]string{}, g.adverts...), g.sending...) {
		g.requireDead(t, txid, parents)
		g.requireInputsClaimed(t, txid)
	}
	for _, txid := range g.refused {
		if got := storageTransactionStatus(t, g.nw, txid); got != wdk.TxStatusFailed {
			t.Fatalf("refused advert %s is %s", txid, got)
		}
		if fundable := fundableOf(t, g.nw, txid); len(fundable) != 0 {
			t.Fatalf("refused advert %s has %d fundable outputs", txid, len(fundable))
		}
	}
}

// §6.5: the end state.
func (g *gateAWallet) requireEndState(t *testing.T, shape gateAShape) {
	t.Helper()
	ctx := context.Background()
	balance, err := BasketSatoshis(ctx, g.nw.inner, wdk.BasketNameForChange, "anvil")
	if err != nil || balance != g.realSats {
		t.Fatalf("default balance %d (%v), want exactly the real coin's %d", balance, err, g.realSats)
	}
	inputs, ref, err := selectFunding(t, g.nw, 1000)
	if err != nil {
		t.Fatal(err)
	}
	abortFunding(t, g.nw, ref)
	for _, in := range inputs {
		if in.txid != g.real {
			t.Fatalf("funding selected %v; want only the real coin", inputs)
		}
	}
	summary, err := g.nw.Summary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rec := summary.Reconcile
	if summary.RepairActive || !rec.Settled || rec.Backlog != 0 || rec.Stranded != 0 || rec.LastPassUnsettled != 0 {
		t.Fatalf("reconcile state %+v, repair active %v", rec, summary.RepairActive)
	}
	if summary.Balances[wdk.BasketNameForChange] != g.realSats || len(summary.Partial) != 0 {
		t.Fatalf("summary balances %v partial %v", summary.Balances, summary.Partial)
	}
	failed := int64(shape.phantoms + shape.adverts + shape.refused + shape.sending)
	for status, want := range map[wdk.TxStatus]int64{wdk.TxStatusCompleted: 1, wdk.TxStatusFailed: failed,
		wdk.TxStatusUnproven: 0, wdk.TxStatusSending: 0, wdk.TxStatusUnprocessed: 0, wdk.TxStatusUnsigned: 0} {
		if got := summary.Transactions[string(status)]; got != want {
			t.Fatalf("summary counts %d %s transactions, want %d: %v", got, status, want, summary.Transactions)
		}
	}
	totals := rec.Totals
	if totals.FailedConflict != shape.phantoms || totals.FailedAncestry != shape.adverts+shape.sending || totals.Mined != 1 {
		t.Fatalf("reconcile totals %+v", totals)
	}
}

// T-5.3: after the repair, a provider that still lists the coin (stale) gets
// no new sweep of it, and nothing is inserted.
func (g *gateAWallet) requireNoResweep(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	before := len(sweepsOf(t, g.nw, g.coin))
	setScannerFixture(t, g.nw.scanner, g.coin)
	res, err := g.nw.scanner.Scan(ctx)
	if err != nil || res.Internalized != 0 || res.AlreadyKnown != 1 {
		t.Fatalf("stale listing scan %+v, %v; want the coin already known", res, err)
	}
	if after := len(sweepsOf(t, g.nw, g.coin)); after != before {
		t.Fatalf("sweeps of the coin %d -> %d after a stale listing", before, after)
	}
	if balance, _ := BasketSatoshis(ctx, g.nw.inner, wdk.BasketNameForChange, "anvil"); balance != g.realSats {
		t.Fatalf("default balance %d after a stale listing, want %d", balance, g.realSats)
	}
}

// T-4.3, wallet half: the healed wallet reports no repair, a real advert
// mint funds from the real coin alone, and the wallet reports the mint
// pending (the gate's pending rule) until the chain mines it, then completed.
func (g *gateAWallet) requireMintFromTheRealCoin(t *testing.T, r *Reconciler) {
	t.Helper()
	ctx := context.Background()
	if g.nw.ReconcileSnapshot().RepairActive() {
		t.Fatal("the healed wallet still reports repair active")
	}
	mint := g.mint(t, storageAnswerAccepted, wdk.TxStatusUnproven)
	for _, in := range g.inputsOf(t, mint) {
		if in.txid != g.real {
			t.Fatalf("the mint spends %s, not the real coin", in.key())
		}
		g.spends.spentBy(in.key(), mint, true)
	}
	if v, err := g.nw.TxVerdict(ctx, mint); err != nil || v != TxVerdictPending {
		t.Fatalf("fresh mint verdict %v, %v; want pending", v, err)
	}
	beef, height := mineAt(t, g.nw.services, readKnownTx(t, g.nw, mint))
	for i := 0; i < 3; i++ {
		addStatusHeader(t, g.nw.services, &chainhash.Hash{byte(i), 0xb8})
	}
	g.ev.beef[mint] = beef
	g.ev.set(mint, arcMinedAt(height), wocNotFound())
	for i := 0; i < 5; i++ {
		r.cycle(ctx)
		if v, _ := g.nw.TxVerdict(ctx, mint); v == TxVerdictCompleted {
			if g.nw.ReconcileSnapshot().RepairActive() {
				t.Fatalf("repair active after the mint completed: %+v", r.Snapshot())
			}
			return
		}
	}
	t.Fatalf("the mined mint is not completed: %s", storageTransactionStatus(t, g.nw, mint))
}
