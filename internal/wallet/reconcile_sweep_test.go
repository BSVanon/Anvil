package wallet

import (
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// addSweep adds a pending scanner sweep of source:0, as the scanner records
// it: the funding label, the coin's description, and the input BEEF.
func (h *reconcileHarness) addSweep(source *transaction.Transaction) string {
	h.t.Helper()
	return h.addSweepAt(source, wdk.TxStatusUnproven, time.Now().Add(-time.Hour))
}

func (h *reconcileHarness) addSweepAt(source *transaction.Transaction, status wdk.TxStatus, created time.Time) string {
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
	h.store.add(&entity.Transaction{Status: status, TxID: &txid, CreatedAt: created,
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
// funding coin still unspent, only its oldest pending sweep is posted again,
// at most once a day, and each re-post walks the network for real even
// though this process already recorded the sweep as accepted; a newer pending
// sweep older than the minimum age does not hold it back and is not posted;
// any other row 9 transaction is only counted, and no transaction is
// changed. The day key names the coin by its full txid; the description
// keeps 16 hex digits.
func TestReconcileSweepRebroadcastsOldestOncePerDay(t *testing.T) {
	svc, network := tmpServicesWithARC(t)
	h := newReconcileHarnessOn(t, ReconcileConfig{}, svc)
	source := sweepSource(5000)
	coin := outpoint{txid: source.TxID().String()}
	h.spends.unspent(coin.key())
	oldest := h.addSweepAt(source, wdk.TxStatusUnproven, time.Now().Add(-3*time.Hour))
	newer := h.addSweepAt(source, wdk.TxStatusUnproven, time.Now().Add(-2*time.Hour))
	plainCoin := randomOutpoint(60)
	h.spends.unspent(plainCoin.key())
	plain := h.addPending(h.spendTx(plainCoin), wdk.TxStatusUnproven)
	// The sweep's acceptance is already recorded: a sticky post would answer
	// from that record and walk nothing.
	svc.broadcasts.recordAccepted(oldest)

	out := h.cycle()
	if out.counts.Swept != 1 || out.counts.SweptAccepted != 1 || out.counts.Unknown != 2 {
		t.Fatalf("counts %+v", out.counts)
	}
	if network.posts(oldest) != 1 || network.posts(newer) != 0 || network.posts(plain) != 0 || h.spends.freshCount() != 1 {
		t.Fatalf("walks: oldest=%d newer=%d plain=%d fresh checks=%d", network.posts(oldest), network.posts(newer),
			network.posts(plain), h.spends.freshCount())
	}
	key := reconcileSweepPrefix + coin.key()
	if _, ok := h.store.kv[key]; !ok || !strings.Contains(key, coin.txid) || len(coin.txid) != 64 {
		t.Fatalf("the re-post time is not kept under the coin's full txid: %q", key)
	}
	if want := "Import P2PKH UTXO " + coin.txid[:16] + ":0"; sweepDescription(coin.txid, 0) != want {
		t.Fatalf("description %q, want %q", sweepDescription(coin.txid, 0), want)
	}

	if out := h.cycle(); out.counts.Swept != 0 || network.posts(oldest) != 1 {
		t.Fatalf("a second re-post within the day: %+v, %d walks", out.counts, network.posts(oldest))
	}

	later := time.Now().Add(25 * time.Hour)
	h.r.now = func() time.Time { return later }
	if out := h.cycle(); out.counts.Swept != 1 || network.posts(oldest) != 2 || network.posts(newer) != 0 {
		t.Fatalf("the next day's re-post did not walk: %+v, %d walks", out.counts, network.posts(oldest))
	}
	if len(h.store.events) != 0 {
		t.Fatalf("a re-post changed a transaction: %d events", len(h.store.events))
	}
	for _, txid := range []string{oldest, newer, plain} {
		if h.store.status(txid) != wdk.TxStatusUnproven {
			t.Fatalf("%s changed", txid)
		}
	}
}

// TestReconcileSweepRefusalCountsAsAWalk: a re-post the network refuses was
// still walked and answered: it is counted swept (refused), and the day's
// time is written so it is not posted again before tomorrow.
func TestReconcileSweepRefusalCountsAsAWalk(t *testing.T) {
	svc, network := tmpServicesWithARC(t)
	network.status = "REJECTED"
	h := newReconcileHarnessOn(t, ReconcileConfig{}, svc)
	source := sweepSource(5100)
	coin := outpoint{txid: source.TxID().String()}
	h.spends.unspent(coin.key())
	sweep := h.addSweep(source)
	out := h.cycle()
	if out.counts.Swept != 1 || out.counts.SweptRefused != 1 || network.posts(sweep) != 1 {
		t.Fatalf("counts %+v, %d walks", out.counts, network.posts(sweep))
	}
	if _, ok := h.store.kv[reconcileSweepPrefix+coin.key()]; !ok {
		t.Fatal("a refused walk must still write the day's time")
	}
}

// TestReconcileSweepNeedsAReachableNetwork: with no ARC client nothing can
// walk the network, so nothing is counted swept and no day key is written.
func TestReconcileSweepNeedsAReachableNetwork(t *testing.T) {
	svc, mempool := tmpServicesWithBroadcaster(t)
	h := newReconcileHarnessOn(t, ReconcileConfig{}, svc)
	source := sweepSource(5200)
	coin := outpoint{txid: source.TxID().String()}
	h.spends.unspent(coin.key())
	sweep := h.addSweep(source)
	if out := h.cycle(); out.counts.Swept != 0 || out.counts.Unknown != 1 || mempool.Has(sweep) {
		t.Fatalf("counts %+v", out.counts)
	}
	if _, ok := h.store.kv[reconcileSweepPrefix+coin.key()]; ok {
		t.Fatal("no walk, yet the day's time was written")
	}
}

// TestReconcileSweepRechecksTheCoinRightBeforeThePost is R-F: right before
// the post the coin is looked up once more past every cache; when that
// answer is not a verified unspent, nothing is posted.
func TestReconcileSweepRechecksTheCoinRightBeforeThePost(t *testing.T) {
	svc, network := tmpServicesWithARC(t)
	h := newReconcileHarnessOn(t, ReconcileConfig{}, svc)
	source := sweepSource(5300)
	coin := outpoint{txid: source.TxID().String()}
	h.spends.unspent(coin.key()) // the cycle's own check: unspent
	h.spends.setFresh(coin.key(), spendwatch.DetailedResult{Status: spendwatch.StatusSpent,
		SpentBy: &spendwatch.SpentBy{TxID: strings.Repeat("b", 64)}})
	sweep := h.addSweep(source)
	out := h.cycle()
	if out.counts.Swept != 0 || network.total() != 0 || h.spends.freshCount() != 1 {
		t.Fatalf("counts %+v, %d walks, %d fresh checks", out.counts, network.total(), h.spends.freshCount())
	}
	if _, ok := h.store.kv[reconcileSweepPrefix+coin.key()]; ok || h.store.status(sweep) != wdk.TxStatusUnproven {
		t.Fatal("a coin found spent on the fresh check must change nothing")
	}
}

// TestReconcileSweepYieldsToANewerSweep is R-F: the oldest sweep is not
// posted while the wallet holds a newer sweep of the same coin that is still
// in flight, younger than the minimum age, whatever its status. A newer
// sweep older than that, pending or not, does not hold it back: the oldest
// is posted, and the newer one is not.
func TestReconcileSweepYieldsToANewerSweep(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  wdk.TxStatus
		created time.Duration // before now
		yields  bool
	}{
		{"newer young and pending", wdk.TxStatusUnproven, time.Minute, true},
		{"newer young and failed", wdk.TxStatusFailed, time.Minute, true},
		{"newer old and pending", wdk.TxStatusUnproven, 2 * time.Hour, false},
		{"newer old and failed", wdk.TxStatusFailed, 2 * time.Hour, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, network := tmpServicesWithARC(t)
			h := newReconcileHarnessOn(t, ReconcileConfig{MinAge: 30 * time.Minute}, svc)
			source := sweepSource(5400)
			coin := outpoint{txid: source.TxID().String()}
			h.spends.unspent(coin.key())
			oldest := h.addSweepAt(source, wdk.TxStatusUnproven, time.Now().Add(-4*time.Hour))
			newer := h.addSweepAt(source, tc.status, time.Now().Add(-tc.created))
			h.cycle()
			if walked := network.posts(oldest) == 1; walked == tc.yields {
				t.Fatalf("oldest walked %d times; yields=%v", network.posts(oldest), tc.yields)
			}
			if network.posts(newer) != 0 {
				t.Fatalf("the newer sweep was posted %d times", network.posts(newer))
			}
		})
	}
}

// TestReconcileSweepNeedsTheCoinDescription: a funding-labelled row whose
// description names another coin is not a sweep of its input.
func TestReconcileSweepNeedsTheCoinDescription(t *testing.T) {
	svc, network := tmpServicesWithARC(t)
	h := newReconcileHarnessOn(t, ReconcileConfig{}, svc)
	source := sweepSource(6000)
	h.spends.unspent(outpoint{txid: source.TxID().String()}.key())
	h.addSweep(source)
	h.store.mu.Lock()
	h.store.rows[0].Description = sweepDescription(source.TxID().String(), 1)
	h.store.mu.Unlock()
	if out := h.cycle(); out.counts.Swept != 0 || out.counts.Unknown != 1 || network.total() != 0 {
		t.Fatalf("counts %+v", out.counts)
	}
}
