package wallet

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/federation"
	advertiser "github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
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

// Gate A builds legacy broadcast states through the scripted wallet broadcaster.
type gateALegacyAdvertWallet struct{ sdk.Interface }

func (w gateALegacyAdvertWallet) CreateAction(ctx context.Context, args sdk.CreateActionArgs, originator string) (*sdk.CreateActionResult, error) {
	args.Options = nil
	return w.Interface.CreateAction(ctx, args, originator)
}

func buildGateAWallet(t *testing.T, shape gateAShape) *gateAWallet {
	t.Helper()
	nw, state := newStorageBroadcastWallet(t)
	g := &gateAWallet{nw: nw, state: state, ev: newFakeEvidence(), spends: newFakeSpends()}
	nw.services.setChainEvidence(g.ev)
	g.ads = federation.NewAdvertiser(gateALegacyAdvertWallet{Interface: nw.Wallet()}, gateAHostingURL, nil, nil, nil)
	g.coin = newScannerPaymentFixture(t, nw, identityLockOf(t, nw), gateACoinSats)
	g.coinOut = outpoint{txid: g.coin.utxo.TxHash, vout: g.coin.utxo.TxPos}

	for i := 0; i < shape.phantoms; i++ {
		g.phantoms = append(g.phantoms, g.sweep(t))
	}
	for i := 0; i < shape.adverts; i++ {
		if i == 0 {
			g.adverts = append(g.adverts, g.mint(t, storageAnswerAccepted, wdk.TxStatusUnproven))
			continue
		}
		g.adverts = append(g.adverts, g.mintFromChange(t, g.adverts[i-1], storageAnswerAccepted, wdk.TxStatusUnproven))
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

// mintFromChange leaves only parent's default-basket change fundable while the
// real advertiser creates this advert. It restores every pinned candidate to
// its prior state before returning, and proves that restoration with a digest.
func (g *gateAWallet) mintFromChange(t *testing.T, parent string, answer int32, want wdk.TxStatus) string {
	t.Helper()
	pin := g.pinDefaultFunding(t, parent)
	defer func() {
		if pin != nil {
			g.restoreDefaultFunding(t, pin)
		}
	}()
	txid := g.mint(t, answer, want)
	g.restoreDefaultFunding(t, pin)
	pin = nil
	return txid
}

type gateAFundingPin struct {
	rows   map[uint]wdk.UTXOStatus
	digest string
}

// pinDefaultFunding takes all default-basket UTXOs other than the parent
// change out of the funder's selectable tiers. The parent change remains on
// its original tier, so CreateAdvertisements still performs real funding.
func (g *gateAWallet) pinDefaultFunding(t *testing.T, parent string) *gateAFundingPin {
	t.Helper()
	ctx := context.Background()
	provider := g.nw.storage.(*storage.Provider)
	outputs, err := provider.OutputsEntity().Read().TxID().Equals(parent).Find(ctx)
	if err != nil {
		t.Fatal(err)
	}
	parentChange := make(map[uint]bool)
	for _, output := range outputs {
		if output.Change && output.BasketName != nil && *output.BasketName == wdk.BasketNameForChange {
			parentChange[output.ID] = true
		}
	}
	if len(parentChange) == 0 {
		t.Fatalf("advert %s has no default-basket change", parent)
	}
	utxos, err := provider.UserUTXOEntity().Read().BasketName().Equals(wdk.BasketNameForChange).Find(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pin := &gateAFundingPin{rows: make(map[uint]wdk.UTXOStatus)}
	for _, utxo := range utxos {
		if !parentChange[utxo.OutputID] {
			pin.rows[utxo.OutputID] = utxo.Status
		}
	}
	if len(pin.rows) == 0 {
		t.Fatal("no default-basket UTXOs to pin")
	}
	pin.digest = g.fundingStateDigest(t, pin.rows)
	unknown := wdk.UTXOStatus(wdk.UTXOStatusUnknown)
	for outputID := range pin.rows {
		if err := provider.UserUTXOEntity().Update(ctx, &entity.UserUTXOUpdateSpecification{
			OutputID: outputID,
			Status:   &unknown,
		}); err != nil {
			t.Fatal(err)
		}
	}
	return pin
}

func (g *gateAWallet) restoreDefaultFunding(t *testing.T, pin *gateAFundingPin) {
	t.Helper()
	ctx := context.Background()
	provider := g.nw.storage.(*storage.Provider)
	for outputID, status := range pin.rows {
		status := status
		if err := provider.UserUTXOEntity().Update(ctx, &entity.UserUTXOUpdateSpecification{
			OutputID: outputID,
			Status:   &status,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if got := g.fundingStateDigest(t, pin.rows); got != pin.digest {
		t.Fatalf("default funding state after pin restore = %s, want %s", got, pin.digest)
	}
}

// fundingStateDigest covers every stored output and UTXO field that can affect
// funding for the pinned candidates. Those candidates exclude the parent
// change (which the new advert intentionally spends) and the new advert's own
// outputs, so matching digests prove the pin itself left no state behind.
func (g *gateAWallet) fundingStateDigest(t *testing.T, rows map[uint]wdk.UTXOStatus) string {
	t.Helper()
	ctx := context.Background()
	provider := g.nw.storage.(*storage.Provider)
	ids := make([]uint, 0, len(rows))
	for outputID := range rows {
		ids = append(ids, outputID)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	h := sha256.New()
	for _, outputID := range ids {
		outputs, err := provider.OutputsEntity().Read().ID(outputID).Find(ctx)
		if err != nil || len(outputs) != 1 {
			t.Fatalf("pinned output %d: count=%d error=%v", outputID, len(outputs), err)
		}
		utxos, err := provider.UserUTXOEntity().Read().OutputID().Equals(outputID).Find(ctx)
		if err != nil || len(utxos) != 1 {
			t.Fatalf("pinned UTXO %d: count=%d error=%v", outputID, len(utxos), err)
		}
		output, utxo := outputs[0], utxos[0]
		fmt.Fprintf(h, "%d|%d|%s|%s|%d|%d|%t|%t|%s|%d|%s|%d|%s|%d|%d|%s|%d|%d|%s|%d\\n",
			output.ID, output.UserID, stringValue(output.TxID), stringValue(output.BasketName), output.TransactionID,
			output.Vout, output.Spendable, output.Change, output.TxStatus, output.Satoshis,
			hex.EncodeToString(output.LockingScript), uintValue(output.SpentBy), output.Description,
			utxo.UserID, utxo.OutputID, utxo.BasketName, utxo.Satoshis, utxo.EstimatedInputSize, utxo.Status, uintValue(utxo.ReservedByID))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func stringValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func uintValue(value *uint) uint {
	if value == nil {
		return 0
	}
	return *value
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
