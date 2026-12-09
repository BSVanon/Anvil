package wallet

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/federation"
	advertiser "github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// gateAShape is the scale of a Gate A wallet.
type gateAShape struct {
	phantoms int // never-mined re-sweeps of the identity coin
	adverts  int // accepted 20-output advert txs, a change chain
	refused  int // adverts the broadcaster refused
	sending  int // adverts whose broadcast stayed ambiguous
}

const (
	gateACoinSats    = 1_000_000
	gateAAdvertWidth = 20
	gateAMinedDepth  = 40 // blocks on top of the real sweep: far past the conflict depth
	gateAHostingURL  = "https://node.example"
)

// gateAWallet is a COLO-2-shaped wallet on the real toolbox database, built
// the way the damage happened: the broadcaster accepted every post (as
// before v3.7.0), the scanner's import swept one identity coin again and
// again, and the advert loop funded 20-output advert txs from the sweeps'
// change. One sweep, made last, is the one the chain mined.
type gateAWallet struct {
	nw       *NodeWallet
	state    *atomic.Int32
	ev       *fakeEvidence
	spends   *fakeSpends
	ads      *federation.Advertiser
	coin     scannerPaymentFixture
	coinOut  outpoint
	phantoms []string
	adverts  []string // creation order; each spends the previous one's change
	refused  []string
	sending  []string
	real     string
	realSats uint64 // every output of the real sweep: its change
}

func buildGateAWallet(t *testing.T, shape gateAShape) *gateAWallet {
	t.Helper()
	nw, state := newStorageBroadcastWallet(t)
	g := &gateAWallet{nw: nw, state: state, ev: newFakeEvidence(), spends: newFakeSpends()}
	nw.services.setChainEvidence(g.ev)
	g.ads = federation.NewAdvertiser(nw.Wallet(), gateAHostingURL, nil, nil, nil)
	g.coin = newScannerPaymentFixture(t, nw, identityLockOf(t, nw), gateACoinSats)
	g.coinOut = outpoint{txid: g.coin.utxo.TxHash, vout: g.coin.utxo.TxPos}

	for i := 0; i < shape.phantoms; i++ {
		g.phantoms = append(g.phantoms, g.sweep(t))
	}
	for i := 0; i < shape.adverts; i++ {
		g.adverts = append(g.adverts, g.mint(t, storageAnswerAccepted, wdk.TxStatusUnproven))
	}
	for i := 0; i < shape.refused; i++ {
		g.refused = append(g.refused, g.mint(t, storageAnswerRefused, wdk.TxStatusFailed))
	}
	for i := 0; i < shape.sending; i++ {
		g.sending = append(g.sending, g.mint(t, storageAnswerAmbiguous, wdk.TxStatusSending))
	}
	state.Store(storageAnswerAccepted)

	g.real = g.sweep(t)
	realTx := readKnownTx(t, nw, g.real)
	for _, out := range realTx.Outputs {
		g.realSats += out.Satoshis
	}
	beef, height := mineAt(t, nw.services, realTx)
	for i := 0; i < gateAMinedDepth; i++ {
		addStatusHeader(t, nw.services, &chainhash.Hash{byte(i), 0xa7})
	}
	g.ev.beef[g.real] = beef
	g.ev.set(g.real, arcMinedAt(height), wocNotFound())
	g.spends.spentBy(g.coinOut.key(), g.real, true)
	return g
}

// sweep has the real scanner import path sweep the identity coin once more
// and returns the new sweep's txid, once its broadcast is accepted.
func (g *gateAWallet) sweep(t *testing.T) string {
	t.Helper()
	before := sweepsOf(t, g.nw, g.coin)
	if err := g.nw.scanner.importDefault(context.Background(), g.coin.beef, g.coin.tx, g.coin.utxo); err != nil {
		t.Fatalf("sweep %d: %v", len(before)+1, err)
	}
	for txid := range sweepsOf(t, g.nw, g.coin) {
		if _, ok := before[txid]; !ok {
			g.waitStatus(t, txid, wdk.TxStatusUnproven)
			return txid
		}
	}
	t.Fatal("the sweep left no new transaction")
	return ""
}

// mint issues one 20-output advert tx through the real federation
// advertiser, with the broadcaster giving answer, and waits for want.
func (g *gateAWallet) mint(t *testing.T, answer int32, want wdk.TxStatus) string {
	t.Helper()
	g.state.Store(answer)
	data := make([]*advertiser.AdvertisementData, 0, gateAAdvertWidth)
	for j := 0; j < gateAAdvertWidth; j++ {
		protocol := overlay.ProtocolSHIP
		if j%2 == 1 {
			protocol = overlay.ProtocolSLAP
		}
		data = append(data, &advertiser.AdvertisementData{Protocol: protocol, TopicOrServiceName: fmt.Sprintf("tm_gatea_%d", j)})
	}
	tagged, err := g.ads.CreateAdvertisements(data)
	if err != nil {
		t.Fatalf("advert issuance: %v", err)
	}
	tx, err := transaction.NewTransactionFromBEEF(tagged.Beef)
	if err != nil {
		t.Fatal(err)
	}
	if len(tx.Outputs) <= gateAAdvertWidth {
		t.Fatalf("advert has %d outputs, want %d tokens and change", len(tx.Outputs), gateAAdvertWidth)
	}
	txid := tx.TxID().String()
	// An advert is a delayed broadcast: the toolbox's background broadcaster
	// or its retry of waiting transactions posts it. The retry races the
	// background post and can fail on a batch the other path holds, so its
	// error is only logged; waitStatus is the check.
	if _, err := g.nw.storage.(*storage.Provider).SendWaitingTransactions(context.Background(), -time.Minute); err != nil {
		t.Logf("send waiting transactions (raced the background broadcast): %v", err)
	}
	g.waitStatus(t, txid, want)
	return txid
}

// waitStatus waits (bounded) for the toolbox's background broadcast of txid
// to settle on want, so the broadcaster's next answer cannot reach it.
func (g *gateAWallet) waitStatus(t *testing.T, txid string, want wdk.TxStatus) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		got := storageTransactionStatus(t, g.nw, txid)
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s stayed %s, want %s", txid, got, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// heal drives a real reconciler, registered as the wallet's own so that
// ReconcileSnapshot and the summary read it, until a pass settles with no
// backlog, for at most maxCycles cycles. It returns the cycles run.
func (g *gateAWallet) heal(t *testing.T, r *Reconciler, maxCycles int) int {
	t.Helper()
	for i := 1; i <= maxCycles; i++ {
		r.cycle(context.Background())
		if s := r.Snapshot(); s.Settled && s.Backlog == 0 && !s.LastCycleFailed {
			return i
		}
	}
	t.Fatalf("not settled after %d cycles: %+v", maxCycles, r.Snapshot())
	return 0
}

// reconciler is a real reconciler on the wallet's store with production
// budgets, no minimum age and no lookup pace, registered as the wallet's.
func (g *gateAWallet) reconciler() *Reconciler {
	r := newReconciler(g.nw.reconcileStore(), g.nw.services, g.spends,
		ReconcileConfig{MinAge: time.Nanosecond}, g.nw.reconcile.lines, g.nw.logger)
	r.pace = 0
	g.nw.SetStatusOverride(r.cache)
	g.nw.reconcile.mu.Lock()
	g.nw.reconcile.reconciler = r
	g.nw.reconcile.mu.Unlock()
	return r
}

// inputsOf is the outpoints txid's stored raw transaction spends.
func (g *gateAWallet) inputsOf(t *testing.T, txid string) []outpoint {
	t.Helper()
	var spent []outpoint
	for _, input := range readKnownTx(t, g.nw, txid).Inputs {
		spent = append(spent, outpoint{txid: input.SourceTXID.String(), vout: input.SourceTxOutIndex})
	}
	return spent
}

// spendsFrom reports whether txid spends an output of parent.
func (g *gateAWallet) spendsFrom(t *testing.T, txid, parent string) bool {
	t.Helper()
	for _, in := range g.inputsOf(t, txid) {
		if in.txid == parent {
			return true
		}
	}
	return false
}

// inSet reports whether txid is one of txids.
func inSet(txid string, txids []string) bool {
	for _, x := range txids {
		if x == txid {
			return true
		}
	}
	return false
}

// requireInputsClaimed: every wallet output txid spends is still claimed by
// it (spent_by set, not spendable), and there is at least one.
func (g *gateAWallet) requireInputsClaimed(t *testing.T, txid string) {
	t.Helper()
	ctx := context.Background()
	claimed := 0
	for _, in := range g.inputsOf(t, txid) {
		rows, err := g.nw.provider.OutputsEntity().Read().TxID().Equals(in.txid).Vout().Equals(in.vout).Find(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			if row.SpentBy == nil || row.Spendable {
				t.Fatalf("%s spends %s, now spent_by=%v spendable=%v", txid, in.key(), row.SpentBy, row.Spendable)
			}
			claimed++
		}
	}
	if claimed == 0 {
		t.Fatalf("%s spends no wallet output", txid)
	}
}
