package wallet

import (
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// TestReconcileStrandedGaugeCountsEachCoinOnce is the stranded gauge (D4,
// report-only): W is a completed wallet transaction whose outputs are
// verified unspent on chain, and dead wallet transactions claim them. Each
// coin counts once, however many dead transactions claim it and in however
// many cycles; the backfill's proofs count too; the gauge survives a
// restart; and W, its outputs and its status are never touched.
func TestReconcileStrandedGaugeCountsEachCoinOnce(t *testing.T) {
	cfg := ReconcileConfig{}
	h := newReconcileHarness(t, cfg)
	wtx := h.spendTx(randomOutpoint(40))
	wtx.AddOutput(&transaction.TransactionOutput{Satoshis: 2000, LockingScript: &script.Script{0x51}})
	W := h.addPending(wtx, wdk.TxStatusCompleted)
	w0, w1 := outpoint{txid: W}, outpoint{txid: W, vout: 1}
	h.spends.unspent(w0.key())
	h.spends.unspent(w1.key())
	X := h.mineConflict(6)
	conflicted := func(i int) outpoint {
		coin := randomOutpoint(i)
		h.spends.spentBy(coin.key(), X, true)
		return coin
	}

	// Two dead transactions claim W:0 in the same cycle.
	T1 := h.addPending(h.spendTx(w0, conflicted(41)), wdk.TxStatusUnproven)
	T2 := h.addPending(h.spendTx(w0, conflicted(42)), wdk.TxStatusUnproven)
	claimed := h.addOutput(W, 0, "default", false)
	h.spentBy(claimed, h.rowID(T1))
	out := h.cycle()
	if h.store.status(T1) != wdk.TxStatusFailed || h.store.status(T2) != wdk.TxStatusFailed {
		t.Fatalf("T1=%s T2=%s", h.store.status(T1), h.store.status(T2))
	}
	if out.counts.Stranded != 1 || h.r.Snapshot().Stranded != 1 {
		t.Fatalf("counts=%+v gauge=%d", out.counts, h.r.Snapshot().Stranded)
	}
	for i := 0; i < 2; i++ {
		if out := h.cycle(); out.counts.Stranded != 0 || h.r.Snapshot().Stranded != 1 {
			t.Fatalf("cycle %d counts=%+v gauge=%d", i, out.counts, h.r.Snapshot().Stranded)
		}
	}

	// A later dead transaction on the same coin counts nothing new.
	T3 := h.addPending(h.spendTx(w0, conflicted(43)), wdk.TxStatusUnproven)
	if out := h.cycle(); h.store.status(T3) != wdk.TxStatusFailed || out.counts.Stranded != 0 || h.r.Snapshot().Stranded != 1 {
		t.Fatalf("T3=%s counts=%+v gauge=%d", h.store.status(T3), out.counts, h.r.Snapshot().Stranded)
	}

	// The backfill proves a failed transaction on W:1 dead: one more coin.
	T4 := h.addFailed(h.spendTx(w1, conflicted(44)))
	h.addOutput(T4, 0, "default", true)
	if out := h.cycle(); out.counts.BackfillProven != 1 || out.counts.Stranded != 1 || h.r.Snapshot().Stranded != 2 {
		t.Fatalf("counts=%+v gauge=%d", out.counts, h.r.Snapshot().Stranded)
	}

	h.reopen(cfg)
	if h.cycle(); h.r.Snapshot().Stranded != 2 {
		t.Fatalf("gauge after a restart = %d", h.r.Snapshot().Stranded)
	}
	if h.store.status(W) != wdk.TxStatusCompleted || !h.listed(claimed) {
		t.Fatalf("W=%s listed=%v", h.store.status(W), h.listed(claimed))
	}
	for _, ev := range h.store.events {
		if ev.TxID == W {
			t.Fatalf("W was sent a status update: %+v", ev)
		}
	}
	for _, call := range h.calls() {
		if call.txid == W {
			t.Fatalf("an output of W was relinquished: %+v", call)
		}
	}
}

// TestReconcileHundredThousandFailedIsBounded: over 100,000 failed
// transactions, every backfill cycle reads at most one batch and one chunk
// of outputs at a time, and asks the upstream at most the lookup budget. One
// in 1,000 is provably dead with a listed output; the rest have nothing
// listed. The first pass releases exactly the dead ones; a second pass
// changes nothing and settles the wallet.
func TestReconcileHundredThousandFailedIsBounded(t *testing.T) {
	if testing.Short() {
		t.Skip("100k synthetic backfill")
	}
	const total, batch, lookups = 100_000, 100, 50
	h := newReconcileHarness(t, ReconcileConfig{Batch: batch, Lookups: lookups})
	X := h.mineConflict(6)
	for i := 0; i < total; i++ {
		coin := randomOutpoint(i)
		tx := h.spendTx(coin)
		txid := tx.TxID().String()
		h.store.add(&entity.Transaction{Status: wdk.TxStatusFailed, TxID: &txid, CreatedAt: time.Now().Add(-time.Hour)},
			&entity.KnownTx{TxID: txid, Status: wdk.ProvenTxStatusInvalid, RawTx: tx.Bytes()})
		if i%1000 == 0 {
			h.spends.spentBy(coin.key(), X, true)
			h.addOutput(txid, 0, "default", true)
		}
	}
	pass := func(n int) (cycles, proven, relinquished int) {
		for {
			out := h.cycle()
			cycles++
			c := out.counts
			if c.Lookups > lookups || c.BackfillExamined > batch || c.BackfillErrors != 0 || len(h.store.events) != 0 {
				t.Fatalf("pass %d cycle %d out of bounds: %+v", n, cycles, c)
			}
			proven += c.BackfillProven
			relinquished += c.Relinquished
			if out.fill != nil && out.fill.ended {
				return cycles, proven, relinquished
			}
			if cycles > total/batch+5 {
				t.Fatalf("pass %d did not end after %d cycles", n, cycles)
			}
		}
	}
	cycles, proven, relinquished := pass(1)
	if cycles != total/batch || proven != total/1000 || relinquished != total/1000 || h.relinquishCalls() != total/1000 {
		t.Fatalf("cycles=%d proven=%d relinquished=%d calls=%d", cycles, proven, relinquished, h.relinquishCalls())
	}
	if records := h.kvWithPrefix(reconcileDeadPrefix); len(records) != total/1000 {
		t.Fatalf("%d records, want %d", len(records), total/1000)
	}
	s := h.store
	if s.outs.maxFailedPage > batch+1 || s.maxReturned > batch+1 || s.maxKnownIDs > batch || s.maxWalletIDs > batch ||
		s.outs.maxOutputsPage > reconcileRelinquishChunk || s.outs.maxUTXOIDs > reconcileRelinquishChunk {
		t.Fatalf("a read exceeded its bound: failed=%d returned=%d known=%d wallet=%d outputs=%d utxos=%d",
			s.outs.maxFailedPage, s.maxReturned, s.maxKnownIDs, s.maxWalletIDs, s.outs.maxOutputsPage, s.outs.maxUTXOIDs)
	}
	if s.outs.failedCalls != cycles {
		t.Fatalf("failed-page reads=%d, want one per cycle (%d)", s.outs.failedCalls, cycles)
	}
	if h.r.Snapshot().Settled {
		t.Fatal("a pass that wrote records does not settle")
	}

	cycles, proven, relinquished = pass(2)
	if cycles != total/batch || proven != 0 || relinquished != 0 || h.relinquishCalls() != total/1000 {
		t.Fatalf("second pass: cycles=%d proven=%d relinquished=%d calls=%d", cycles, proven, relinquished, h.relinquishCalls())
	}
	if snap := h.r.Snapshot(); !snap.Settled || snap.BackfillPasses != 2 || snap.BackfillUnsettled != 0 {
		t.Fatalf("snapshot %+v", snap)
	}
}
