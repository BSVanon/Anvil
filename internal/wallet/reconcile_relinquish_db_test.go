package wallet

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// relinquishGate is the real store with relinquishOutput switched off on
// demand, so a test can look at the wallet between a failure and its
// relinquish.
type relinquishGate struct {
	providerReconcileStore
	off atomic.Bool
}

func (g *relinquishGate) RelinquishOutput(ctx context.Context, basket, txid string, vout uint32) error {
	if g.off.Load() {
		return errors.New("relinquish switched off")
	}
	return g.providerReconcileStore.RelinquishOutput(ctx, basket, txid, vout)
}

// fundableOf is the fundable-index rows of txids' outputs, by outpoint.
func fundableOf(t *testing.T, nw *NodeWallet, txids ...string) map[outpoint]*entity.UserUTXO {
	t.Helper()
	ctx := context.Background()
	found := make(map[outpoint]*entity.UserUTXO)
	for _, txid := range txids {
		outputs, err := nw.provider.OutputsEntity().Read().TxID().Equals(txid).Find(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, output := range outputs {
			rows, err := nw.provider.UserUTXOEntity().Read().OutputID().Equals(output.ID).Find(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) > 0 {
				found[outpoint{txid: txid, vout: output.Vout}] = rows[0]
			}
		}
	}
	return found
}

// selectFunding asks the wallet to fund a payment of sats without signing
// it: the toolbox selects and reserves inputs from its fundable index. It
// returns the selected outpoints and the action's reference for abort.
func selectFunding(t *testing.T, nw *NodeWallet, sats uint64) ([]outpoint, []byte, error) {
	t.Helper()
	lock, _ := script.NewFromHex("76a9140000000000000000000000000000000000000000ac")
	sign := false
	created, err := nw.inner.CreateAction(context.Background(), sdk.CreateActionArgs{
		Description: "funding selection probe",
		Outputs: []sdk.CreateActionOutput{{
			LockingScript: []byte(*lock), Satoshis: sats, OutputDescription: "probe payment",
		}},
		Options: &sdk.CreateActionOptions{SignAndProcess: &sign},
	}, "anvil")
	if err != nil {
		return nil, nil, err
	}
	if created.SignableTransaction == nil {
		t.Fatal("an unsigned action returned no signable transaction")
	}
	tx, err := transaction.NewTransactionFromBEEF(created.SignableTransaction.Tx)
	if err != nil {
		t.Fatal(err)
	}
	var inputs []outpoint
	for _, input := range tx.Inputs {
		inputs = append(inputs, outpoint{txid: input.SourceTXID.String(), vout: input.SourceTxOutIndex})
	}
	return inputs, created.SignableTransaction.Reference, nil
}

func abortFunding(t *testing.T, nw *NodeWallet, reference []byte) {
	t.Helper()
	if _, err := nw.inner.AbortAction(context.Background(), sdk.AbortActionArgs{Reference: reference}, "anvil"); err != nil {
		t.Fatal(err)
	}
}

// TestReconcileReleasesDeadChangeFromRealFunding is the phantom-funds repair
// on a real toolbox database:
//
//   - R2 pin: after the toolbox fails a transaction, its change is still in
//     the fundable index, and funding selects it;
//   - an output an unsigned action has reserved is left alone and counted
//     waiting, and the toolbox's relinquishOutput keeps a reserved row
//     anyway;
//   - once the action is aborted, the next cycle releases it, and funding
//     then selects only the real coin;
//   - no info line logged during a cycle names a transaction.
func TestReconcileReleasesDeadChangeFromRealFunding(t *testing.T) {
	logs := &lockedBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	ctx := context.Background()

	p := newPhantomWallet(t)
	gate := &relinquishGate{providerReconcileStore: p.nw.reconcileStore()}
	gate.off.Store(true)
	r := newReconciler(gate, p.nw.services, p.spends, ReconcileConfig{MinAge: time.Nanosecond}, p.nw.reconcile.lines, p.nw.logger)
	r.pace = 0
	p.nw.SetStatusOverride(r.cache)
	var cycleLogs strings.Builder
	cycle := func() ReconcileCounts {
		before := len(logs.String())
		r.cycle(ctx)
		cycleLogs.WriteString(logs.String()[before:])
		return r.Snapshot().Cycle
	}

	cycle()
	for txid, want := range map[string]wdk.TxStatus{p.G: wdk.TxStatusCompleted, p.F: wdk.TxStatusFailed,
		p.T1: wdk.TxStatusFailed, p.T2: wdk.TxStatusFailed} {
		if got := p.status(t, txid); got != want {
			t.Fatalf("status %s, want %s", got, want)
		}
	}

	// R2: the failed transactions' change is still fundable, and funding
	// picks it to cover more than the real coin holds.
	dead := fundableOf(t, p.nw, p.F, p.T1, p.T2)
	if len(dead) == 0 {
		t.Fatal("R2 pin: no output of a failed transaction is fundable; the toolbox now releases it itself")
	}
	inputs, reference, err := selectFunding(t, p.nw, 150_000)
	if err != nil {
		t.Fatalf("R2 pin: funding refused although dead change is fundable: %v", err)
	}
	var reserved outpoint
	held := 0 // dead outputs the action holds
	for _, input := range inputs {
		if dead[input] != nil {
			reserved = input
			held++
		}
	}
	if reserved.txid == "" {
		t.Fatalf("R2 pin: funding selected %v, none of the dead outputs %v", inputs, dead)
	}
	if row := fundableOf(t, p.nw, reserved.txid)[reserved]; row == nil || row.ReservedByID == nil {
		t.Fatalf("the selected dead output is not reserved: %+v", row)
	}

	// The reserved output waits; every other dead output is released.
	gate.off.Store(false)
	if c := cycle(); c.RelinquishWaiting != held || c.Relinquished == 0 {
		t.Fatalf("a reserved dead output was not counted waiting: %+v", c)
	}
	left := fundableOf(t, p.nw, p.F, p.T1, p.T2)
	if left[reserved] == nil {
		t.Fatal("the reserved dead output left the fundable index while its action was in flight")
	}
	for at, row := range left {
		if row.ReservedByID == nil {
			t.Fatalf("an unreserved dead output is still fundable: %s", at.key())
		}
	}

	// Toolbox pin: relinquishOutput on a reserved row answers relinquished
	// and keeps the row. This is why the reconciler skips reserved rows and
	// counts an output released only once its row reads back gone.
	if err := gate.providerReconcileStore.RelinquishOutput(ctx, "", reserved.txid, reserved.vout); err != nil {
		t.Fatalf("toolbox pin: relinquishOutput on a reserved row: %v", err)
	}
	if row := fundableOf(t, p.nw, reserved.txid)[reserved]; row == nil || row.ReservedByID == nil {
		t.Fatalf("toolbox pin: relinquishOutput dropped a reserved row: %+v", row)
	}

	// The action ends; the next cycle releases the output.
	abortFunding(t, p.nw, reference)
	if row := fundableOf(t, p.nw, reserved.txid)[reserved]; row == nil || row.ReservedByID != nil {
		t.Fatalf("after abort the dead output is not fundable and unreserved: %+v", row)
	}
	if c := cycle(); c.Relinquished != held || c.RelinquishWaiting != 0 {
		t.Fatalf("the released reservation was not relinquished: %+v", c)
	}
	if left := fundableOf(t, p.nw, p.F, p.T1, p.T2); len(left) != 0 {
		t.Fatalf("dead outputs still fundable: %v", left)
	}

	// Funding now has only the real coin, G's.
	if _, _, err := selectFunding(t, p.nw, 150_000); err == nil {
		t.Fatal("funding covered 150,000 sats from a wallet whose only real coin holds 100,000")
	}
	inputs, reference, err = selectFunding(t, p.nw, 50_000)
	if err != nil {
		t.Fatal(err)
	}
	for _, input := range inputs {
		if input.txid != p.G {
			t.Fatalf("funding selected %s, not G's coin", input.key())
		}
	}
	abortFunding(t, p.nw, reference)

	if c := cycle(); c.Relinquished != 0 || c.RelinquishWaiting != 0 || c.Errors != 0 {
		t.Fatalf("a settled wallet changed again: %+v", c)
	}
	for _, line := range strings.Split(cycleLogs.String(), "\n") {
		requireNo64Hex(t, line)
	}
	if !strings.Contains(cycleLogs.String(), "wallet reconcile cycle") {
		t.Fatal("no cycle line logged")
	}
}
