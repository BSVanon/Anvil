package wallet

import (
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// addSweep adds a pending scanner sweep of source:0, as the scanner records
// it: the funding label, the coin's description, and the input BEEF.
func (h *reconcileHarness) addSweep(source *transaction.Transaction) string {
	h.t.Helper()
	tx := transaction.NewTransaction()
	tx.Version = 1
	tx.AddInputFromTx(source, 0, nil)
	tx.Inputs[0].UnlockingScript = &script.Script{}
	h.sats++
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: h.sats, LockingScript: &script.Script{0x51}})
	inputBEEF, err := tx.AtomicBEEF(false)
	if err != nil {
		h.t.Fatal(err)
	}
	txid := tx.TxID().String()
	h.store.add(&entity.Transaction{Status: wdk.TxStatusUnproven, TxID: &txid, CreatedAt: time.Now().Add(-time.Hour),
		Labels: []string{sweepLabel}, Description: sweepDescription(source.TxID().String(), 0), InputBEEF: inputBEEF},
		&entity.KnownTx{TxID: txid, Status: wdk.ProvenTxStatusUnmined, RawTx: tx.Bytes(), InputBEEF: inputBEEF})
	return txid
}

func sweepSource(sats uint64) *transaction.Transaction {
	source := transaction.NewTransaction()
	source.Version = 1
	source.AddOutput(&transaction.TransactionOutput{Satoshis: sats, LockingScript: &script.Script{0x51}})
	source.MerklePath = transaction.NewMerklePath(1, [][]*transaction.PathElement{{{Offset: 0, Hash: source.TxID()}}})
	return source
}

// TestReconcileSweepRebroadcastsOldestOncePerDay is decision D1: for a
// funding coin still unspent, only the oldest pending sweep is posted again,
// at most once a day; any other row 9 transaction is only counted, and no
// transaction is changed.
func TestReconcileSweepRebroadcastsOldestOncePerDay(t *testing.T) {
	svc, mempool := tmpServicesWithBroadcaster(t)
	h := newReconcileHarnessOn(t, ReconcileConfig{}, svc)
	source := sweepSource(5000)
	coin := outpoint{txid: source.TxID().String()}
	h.spends.unspent(coin.key())
	oldest := h.addSweep(source)
	newer := h.addSweep(source)
	plainCoin := randomOutpoint(60)
	h.spends.unspent(plainCoin.key())
	plain := h.addPending(h.spendTx(plainCoin), wdk.TxStatusUnproven)

	out := h.cycle()
	if out.counts.Swept != 1 || out.counts.Unknown != 2 {
		t.Fatalf("counts %+v", out.counts)
	}
	if !mempool.Has(oldest) || mempool.Has(newer) || mempool.Has(plain) {
		t.Fatalf("posted: oldest=%v newer=%v plain=%v", mempool.Has(oldest), mempool.Has(newer), mempool.Has(plain))
	}
	if _, ok := h.store.kv[reconcileSweepPrefix+coin.key()]; !ok {
		t.Fatal("the rebroadcast time is not kept")
	}

	mempool.Remove(oldest)
	if out := h.cycle(); out.counts.Swept != 0 || mempool.Has(oldest) {
		t.Fatalf("a second rebroadcast within the day: %+v", out.counts)
	}

	later := time.Now().Add(25 * time.Hour)
	h.r.now = func() time.Time { return later }
	if out := h.cycle(); out.counts.Swept != 1 || !mempool.Has(oldest) {
		t.Fatalf("no rebroadcast after a day: %+v", out.counts)
	}
	if len(h.store.events) != 0 {
		t.Fatalf("a rebroadcast changed a transaction: %d events", len(h.store.events))
	}
	for _, txid := range []string{oldest, newer, plain} {
		if h.store.status(txid) != wdk.TxStatusUnproven {
			t.Fatalf("%s changed", txid)
		}
	}
}

// TestReconcileSweepNeedsTheCoinDescription: a funding-labelled row whose
// description names another coin is not a sweep of its input.
func TestReconcileSweepNeedsTheCoinDescription(t *testing.T) {
	svc, mempool := tmpServicesWithBroadcaster(t)
	h := newReconcileHarnessOn(t, ReconcileConfig{}, svc)
	source := sweepSource(6000)
	h.spends.unspent(outpoint{txid: source.TxID().String()}.key())
	txid := h.addSweep(source)
	h.store.mu.Lock()
	h.store.rows[0].Description = sweepDescription(source.TxID().String(), 1)
	h.store.mu.Unlock()
	if out := h.cycle(); out.counts.Swept != 0 || out.counts.Unknown != 1 || mempool.Has(txid) {
		t.Fatalf("counts %+v", out.counts)
	}
}
