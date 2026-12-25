package wallet

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/brc29"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

const nodePostTopic = "tm_fixture"

type nodePostRegtest struct {
	*noSendNetwork
	rpc     noSendRegtestRPC
	submit  string
	spender string
	posts   []string
	// strictSpent marks inputs the strict all-provider check refuses;
	// strictChecked records every input it was asked about.
	strictSpent   map[string]bool
	strictChecked []string
	// staleUnspent makes the all-provider check answer "unspent" whatever
	// the chain holds; status, when set, overrides the status check.
	staleUnspent bool
	status       *nodepost.OriginalStatus
}

func (n *noSendNetwork) PinRootAtDepth(ctx context.Context, root *chainhash.Hash, height, minimum uint32) func() {
	n.mu.Lock()
	defer n.mu.Unlock()
	expected, ok := n.roots[height]
	if ctx.Err() != nil || !ok || expected != *root || height == 0 || height > n.tip || n.tip-height+1 < minimum {
		return nil
	}
	return func() {}
}

func (n *nodePostRegtest) FetchBEEFQuiet(ctx context.Context, id string) ([]byte, string, error) {
	result, err := n.MerklePath(ctx, id)
	if err != nil || result == nil {
		return nil, "", err
	}
	n.mu.Lock()
	raw := n.raw[id]
	n.mu.Unlock()
	tx, err := transaction.NewTransactionFromBytes(raw)
	if err != nil {
		return nil, "", err
	}
	tx.MerklePath = result.MerklePath
	beef, err := tx.AtomicBEEF(false)
	return beef, "regtest", err
}

func (n *nodePostRegtest) BroadcastBEEFThroughWalk(ctx context.Context, data []byte) (*txrelay.BroadcastResult, error) {
	tx, err := transaction.NewTransactionFromBEEF(data)
	if err != nil {
		return nil, err
	}
	id := tx.TxID().String()
	n.posts = append(n.posts, id)
	if id != n.submit {
		return nil, errors.New("fixture endpoint unavailable for this candidate")
	}
	result, err := n.rpc.call(ctx, "sendrawtransaction", tx.Hex())
	if err != nil {
		known, e := n.rpc.call(ctx, "getrawtransaction", id)
		if e != nil || known != tx.Hex() {
			return nil, err
		}
		return &txrelay.BroadcastResult{TxID: id, Accepted: true, AlreadyKnown: true}, nil
	}
	if result != id {
		return nil, errors.New("node txid mismatch")
	}
	return &txrelay.BroadcastResult{TxID: id, Accepted: true}, n.broadcast(tx.Bytes())
}

func (n *nodePostRegtest) Check(context.Context, string) (bool, string, error) {
	return n.spender != "", n.spender, nil
}

// CheckUnspentEverywhere reads the regtest node's UTXO set, mempool included,
// when one runs; otherwise it follows the fixture's reported spender.
func (n *nodePostRegtest) CheckUnspentEverywhere(ctx context.Context, coin, _ string) bool {
	n.strictChecked = append(n.strictChecked, coin)
	if n.strictSpent != nil && n.strictSpent[coin] {
		return false
	}
	if n.staleUnspent {
		return true
	}
	if n.rpc.cli == "" {
		return n.spender == ""
	}
	outpoint, err := transaction.OutpointFromString(coin)
	if err != nil {
		return false
	}
	out, err := n.rpc.call(ctx, "gettxout", outpoint.Txid.String(), strconv.FormatUint(uint64(outpoint.Index), 10), "true")
	return err == nil && out != "" && out != "null"
}

func regtestPoster(dir string, f *noSendLifecycle, n *nodePostRegtest, w nodepost.Wallet) *nodepost.Poster {
	return nodepost.Open(dir, 2, nodepost.Dependencies{Headers: f.network, Proofs: n, Spends: n, Status: n, Wallet: w, Broadcaster: n})
}

func submitRegtestAdvert(t *testing.T, p *nodepost.Poster, f *noSendLifecycle) string {
	t.Helper()
	id, err := p.Submit(t.Context(), nodePostTopic, f.signed.Tx, string(f.ref), nodePostFixtureFunding(f.raw))
	if err != nil || id != f.signed.Txid.String() {
		t.Fatalf("submit advert: %s %v", id, err)
	}
	return id
}

func processRegtestAdvert(t *testing.T, p *nodepost.Poster) {
	t.Helper()
	if err := p.Process(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func (n *nodePostRegtest) updateTip(t *testing.T) uint32 {
	t.Helper()
	tip, err := strconv.ParseUint(n.rpc.require(t, "getblockcount"), 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	n.mu.Lock()
	n.tip = uint32(tip)
	n.mu.Unlock()
	return uint32(tip)
}

func (n *nodePostRegtest) mine(t *testing.T, f *noSendLifecycle, id, miner string) {
	t.Helper()
	block := n.rpc.mine(t, "1", miner)[0]
	proof := n.rpc.proof(t, block, id)
	if got := n.rpc.require(t, "getblockhash", fmt.Sprint(proof.BlockHeader.Height)); got != block {
		t.Fatalf("proof block is off the active chain: %s", got)
	}
	f.recordRegtestProof(t, id, proof, n.updateTip(t))
}

type brokenNodePostWallet struct{ *NodeWallet }

func (w brokenNodePostWallet) MergeMined(ctx context.Context, c nodepost.Candidate, beef []byte, pin nodepost.ProofPin) error {
	if err := w.NodeWallet.MergeMined(ctx, c, beef, pin); err != nil {
		return err
	}
	action, err := w.advertAction(ctx, c)
	if err != nil {
		return err
	}
	rows, err := w.advertOutputs(ctx, action.ID)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row.Change {
			if err := w.provider.UserUTXOEntity().Update(ctx, &entity.UserUTXOUpdateSpecification{OutputID: row.ID, ReservedByID: &action.ID}); err != nil {
				return err
			}
		}
	}
	return w.NodeWallet.MergeMined(ctx, c, beef, pin)
}

func TestNodePostRegtest(t *testing.T) {
	bin := requireNoSendRegtestBin(t)
	for _, mode := range []string{"proof", "broken-readback", "external-competitor", "replacement-wins", "original-wins", "multi-replacement-wins", "multi-original-wins", "multi-strict-refused", "multi-reported-mined"} {
		t.Run(mode, func(t *testing.T) {
			rpc := startNoSendRegtest(t, bin)
			f := openNoSendLifecycle(t)
			miner := fundNoSendRegtest(t, rpc, f)
			n := &nodePostRegtest{noSendNetwork: f.network, rpc: rpc}
			if strings.HasPrefix(mode, "multi-") {
				buildMultiInputNodePost(t, f, n, func(id string) {
					rpc.require(t, "sendrawtransaction", f.raw.Hex())
					n.mine(t, f, id, miner)
				})
			} else {
				f.build(t)
			}
			dir := t.TempDir()
			var wallet nodepost.Wallet = f.wallet
			if mode == "broken-readback" {
				wallet = brokenNodePostWallet{f.wallet}
			}
			p := regtestPoster(dir, f, n, wallet)
			id := submitRegtestAdvert(t, p, f)
			switch mode {
			case "external-competitor":
				runExternalNodePostCompetitor(t, p, n, f, miner)
			case "multi-strict-refused":
				runStrictRefusedNodePost(t, dir, p, n, f, miner, id)
			case "multi-reported-mined":
				runReportedMinedNodePost(t, dir, p, n, f, miner, id)
			case "replacement-wins", "original-wins", "multi-replacement-wins", "multi-original-wins":
				runOfflineNodePostWin(t, dir, p, n, f, miner, id, mode == "replacement-wins" || mode == "multi-replacement-wins")
			default:
				n.submit = id
				processRegtestAdvert(t, p)
				n.mine(t, f, id, miner)
				processRegtestAdvert(t, p)
				if mode == "broken-readback" {
					rows := p.Doctor(n.tip)
					if !p.Pending(nodePostTopic) || len(rows) != 1 || rows[0].Code != "wallet_readback_failed" {
						t.Fatalf("broken readback: rows=%+v pending=%v", rows, p.Pending(nodePostTopic))
					}
					if f.storedAction(t).Status != wdk.TxStatusCompleted {
						t.Fatal("the proof path never completed the action before read-back")
					}
					return
				}
				if p.Pending(nodePostTopic) {
					t.Fatalf("proof did not retire the advert: %+v", p.Doctor(n.tip))
				}
				f.requireState(t, noSendMined)
				spendNodePostChange(t, n, f, miner, id)
			}
			f.requirePosts(t, 0)
		})
	}
}

func runExternalNodePostCompetitor(t *testing.T, p *nodepost.Poster, n *nodePostRegtest, f *noSendLifecycle, miner string) {
	t.Helper()
	input := f.changes(t, f.funding)[0]
	tx := f.raw.Clone()
	for _, output := range tx.Outputs {
		if output.Satoshis > 10 {
			output.Satoshis -= 10
			break
		}
	}
	key, err := ec.PrivateKeyFromWif(testWIF)
	if err != nil {
		t.Fatal(err)
	}
	sender, err := ec.PublicKeyFromString(*input.SenderIdentityKey)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := brc29.Unlock(sender, brc29.KeyID{DerivationPrefix: *input.DerivationPrefix, DerivationSuffix: *input.DerivationSuffix}, key)
	if err != nil {
		t.Fatal(err)
	}
	tx.Inputs[0].SetSourceTxOutput(f.raw.Inputs[0].SourceTxOutput())
	tx.Inputs[0].UnlockingScript, err = unlock.Sign(tx, 0)
	if err != nil {
		t.Fatal(err)
	}
	id := n.rpc.require(t, "sendrawtransaction", tx.Hex())
	if err := n.broadcast(tx.Bytes()); err != nil {
		t.Fatal(err)
	}
	n.spender = id
	processRegtestAdvert(t, p)
	if f.storedAction(t).Status != wdk.TxStatusNoSend {
		t.Fatal("spent status without proof changed wallet")
	}
	n.mine(t, f, id, miner)
	for depth := 1; depth < 6; depth++ {
		processRegtestAdvert(t, p)
		if !p.Pending(nodePostTopic) || f.storedAction(t).Status != wdk.TxStatusNoSend {
			t.Fatalf("competitor retired original at depth %d", depth)
		}
		n.rpc.mine(t, "1", miner)
		n.updateTip(t)
	}
	processRegtestAdvert(t, p)
	if p.Pending(nodePostTopic) {
		t.Fatalf("deep competitor did not retire: %+v", p.Doctor(n.tip))
	}
	f.requireActionChange(t, noSendConflictFailed)
	f.requireListed(t, nil)
	f.requireFunding(t, false, "")
	n.rpc.requireStuckCoinSpent(t, f.funding, input.Vout)
}

func runOfflineNodePostWin(t *testing.T, dir string, p *nodepost.Poster, n *nodePostRegtest, f *noSendLifecycle, miner, original string, replacementWins bool) {
	t.Helper()
	n.rpc.mine(t, "2", miner)
	n.updateTip(t)
	lock, err := nodepost.LockDataDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	f.wallet.Close()
	offline, err := openAdvertRecovery(testWIF, filepath.Dir(f.path), f.network, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		lock.Close()
		t.Fatal(err)
	}
	replacementID, err := p.ReplaceOffline(t.Context(), lock, nodePostTopic, offline.PrepareAdvertReplacement(testWIF))
	offline.Close()
	lock.Close()
	if err != nil || replacementID == original || replacementID == "" {
		t.Fatalf("offline replacement: %s %v", replacementID, err)
	}
	f.open(t)
	f.requireFunding(t, false, "")
	requireNodePostInputClaims(t, f.wallet, f.raw, replacementID, true)
	candidate, pending, err := p.Status(nodePostTopic)
	if err != nil || !pending || candidate.Replacement != replacementID {
		t.Fatalf("offline durable status: %+v %t %v", candidate, pending, err)
	}
	winner, loser := original, replacementID
	if replacementWins {
		winner, loser = loser, winner
	}
	n.submit = winner
	p = regtestPoster(dir, f, n, f.wallet)
	processRegtestAdvert(t, p)
	if len(n.posts) != 2 || n.posts[0] != original || n.posts[1] != replacementID {
		t.Fatalf("restart did not try both candidates: %v", n.posts)
	}
	n.mine(t, f, winner, miner)
	for depth := 1; depth < 6; depth++ {
		processRegtestAdvert(t, p)
		if !p.Pending(nodePostTopic) || f.known(t, winner).Status != wdk.ProvenTxStatusNoSend || f.known(t, loser).Status != wdk.ProvenTxStatusNoSend {
			t.Fatalf("settled before depth six (depth %d)", depth)
		}
		f.requireFunding(t, false, "")
		requireNodePostInputClaims(t, f.wallet, f.raw, replacementID, true)
		n.rpc.mine(t, "1", miner)
		n.updateTip(t)
	}
	processRegtestAdvert(t, p)
	if p.Pending(nodePostTopic) || f.known(t, winner).Status != wdk.ProvenTxStatusCompleted || f.known(t, loser).Status != wdk.ProvenTxStatusDoubleSpend {
		t.Fatalf("candidate pair did not settle: %+v", p.Doctor(n.tip))
	}
	walletRows, err := f.wallet.reconcileStore().WalletTxs(t.Context(), []string{winner, loser})
	if err != nil || walletRows[loser] == nil || walletRows[loser].Status != wdk.TxStatusFailed {
		t.Fatalf("loser failed status: %v %v", walletRows[loser], err)
	}
	requireNodePostInputClaims(t, f.wallet, f.raw, winner, false)
	f.requireFunding(t, true, winner)
	listed := make(map[string]uint64)
	for _, change := range f.changes(t, winner) {
		listed[fmt.Sprintf("%s.%d", winner, change.Vout)] = uint64(change.Satoshis)
	}
	f.requireListed(t, listed)
	for _, input := range f.raw.Inputs {
		n.rpc.requireStuckCoinSpent(t, input.SourceTXID.String(), input.SourceTxOutIndex)
	}
	spendNodePostChange(t, n, f, miner, winner)
}

func spendNodePostChange(t *testing.T, n *nodePostRegtest, f *noSendLifecycle, miner, winner string) {
	t.Helper()
	changeSpend := *f
	changeSpend.funding = winner
	changeSpend.buildFollowup(t)
	n.rpc.mineStuckWinner(t, &changeSpend, miner)
}
