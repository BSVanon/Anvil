package wallet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/publication"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// runStrictRefusedNodePost mines a transaction spending only input three to
// six confirmations while the cached spend check still answers "unspent".
// The all-provider check reads the node's UTXO set, so the offline
// replacement is refused and nothing changes: the journal, the marker, the
// wallet's claims and actions, and the original's other inputs on chain.
func runStrictRefusedNodePost(t *testing.T, dir string, p *nodepost.Poster, n *nodePostRegtest, f *noSendLifecycle, miner, original string) {
	t.Helper()
	fee := f.changes(t, f.funding)[0]
	if got := f.raw.Inputs[2]; got.SourceTXID.String() != *fee.TxID || got.SourceTxOutIndex != fee.Vout {
		t.Fatalf("input three is not the fee coin: %s.%d", got.SourceTXID, got.SourceTxOutIndex)
	}
	competitor := spendOnlyInput(t, f.wallet, fee, 200)
	if id := n.rpc.require(t, "sendrawtransaction", competitor.Hex()); id != competitor.TxID().String() {
		t.Fatalf("competitor txid %s", id)
	}
	if err := n.broadcast(competitor.Bytes()); err != nil {
		t.Fatal(err)
	}
	n.mine(t, f, competitor.TxID().String(), miner)
	n.rpc.mine(t, "5", miner)
	n.updateTip(t)
	if spent, _, err := n.Check(t.Context(), nodePostFixtureFunding(f.raw)[2]); err != nil || spent {
		t.Fatal("the cached check should still answer unspent")
	}
	journal := filepath.Join(dir, publication.JournalFileName)
	before, err := os.ReadFile(journal)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := nodepost.LockDataDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	f.wallet.Close()
	offline, err := openAdvertRecovery(testWIF, filepath.Dir(f.path), f.network, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	actions := outgoingActions(t, offline)
	id, err := p.ReplaceOffline(t.Context(), lock, nodePostTopic, offline.PrepareAdvertReplacement(testWIF))
	after, readErr := os.ReadFile(journal)
	if id != "" || !errors.Is(err, nodepost.ErrReplacement) || readErr != nil || !bytes.Equal(before, after) || nodepost.RecoveryInterrupted(dir) {
		t.Fatalf("strict refusal: id=%q err=%v read=%v", id, err, readErr)
	}
	requireNodePostInputClaims(t, offline, f.raw, original, true)
	if got := outgoingActions(t, offline); got != actions {
		t.Fatalf("the wallet created %d new actions", got-actions)
	}
	offline.Close()
	for i, input := range f.raw.Inputs[:2] {
		if out := n.rpc.require(t, "gettxout", input.SourceTXID.String(), strconv.FormatUint(uint64(input.SourceTxOutIndex), 10), "true"); out == "" {
			t.Fatalf("input %d was spent on chain", i+1)
		}
	}
	f.open(t)
	status, pending, err := p.Status(nodePostTopic)
	if err != nil || !pending || status.Replacement != "" || status.TxID != original {
		t.Fatalf("original entry changed: %+v %t %v", status, pending, err)
	}
}

// reportsMined reads the regtest node's record of txid's first output: a
// confirmation count above zero is the status report "mined at a height".
func (r noSendRegtestRPC) reportsMined(ctx context.Context, txid string) bool {
	out, err := r.call(ctx, "gettxout", txid, "0", "false")
	var record struct {
		Confirmations int64 `json:"confirmations"`
	}
	return err == nil && json.Unmarshal([]byte(out), &record) == nil && record.Confirmations > 0
}

// OriginalStatus is the fixture's status check: the regtest node's record
// when one runs, otherwise whether the fake network mined the txid.
func (n *nodePostRegtest) OriginalStatus(ctx context.Context, txid string) nodepost.OriginalStatus {
	if n.status != nil {
		return *n.status
	}
	mined := false
	if n.rpc.cli != "" {
		mined = n.rpc.reportsMined(ctx, txid)
	} else {
		_, err := n.MerklePath(ctx, txid)
		mined = err == nil
	}
	if mined {
		return nodepost.StatusMinedReported
	}
	return nodepost.StatusClean
}

// runReportedMinedNodePost (fix 4 item 1, fix 5) mines the three-input
// original on the regtest chain to eight confirmations and withholds its
// proof from the node. The status check reads the regtest node, which
// reports it mined; the all-provider check would answer a stale "unspent". The offline replacement refuses with the
// reported-mined code and changes nothing: journal, marker, claims and
// actions. Once the proof is available, the daemon settles the original.
func runReportedMinedNodePost(t *testing.T, dir string, p *nodepost.Poster, n *nodePostRegtest, f *noSendLifecycle, miner, original string) {
	t.Helper()
	n.submit = original
	processRegtestAdvert(t, p)
	block := n.rpc.mine(t, "1", miner)[0]
	n.rpc.mine(t, "7", miner)
	n.updateTip(t)
	n.staleUnspent = true
	if !n.rpc.reportsMined(t.Context(), original) {
		t.Fatal("the regtest node does not report the original mined")
	}
	journal := filepath.Join(dir, publication.JournalFileName)
	before, err := os.ReadFile(journal)
	if err != nil {
		t.Fatal(err)
	}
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
	actions := outgoingActions(t, offline)
	id, err := p.ReplaceOfflineChecked(t.Context(), lock, nodePostTopic, offline.PrepareAdvertReplacement(testWIF), offline.AdvertOriginalHolds)
	after, readErr := os.ReadFile(journal)
	if id != "" || !errors.Is(err, nodepost.ErrReportedMined) || readErr != nil || !bytes.Equal(before, after) || nodepost.RecoveryInterrupted(dir) || len(n.strictChecked) != 0 {
		t.Fatalf("reported-mined refusal: id=%q err=%v read=%v checked=%v", id, err, readErr, n.strictChecked)
	}
	requireNodePostInputClaims(t, offline, f.raw, original, true)
	if got := outgoingActions(t, offline); got != actions {
		t.Fatalf("the wallet created %d new actions", got-actions)
	}
	offline.Close()
	lock.Close()
	f.recordRegtestProof(t, original, n.rpc.proof(t, block, original), n.updateTip(t))
	f.open(t)
	p = regtestPoster(dir, f, n, f.wallet)
	processRegtestAdvert(t, p)
	if p.Pending(nodePostTopic) || f.known(t, original).Status != wdk.ProvenTxStatusCompleted {
		t.Fatal("the original did not settle on its verified proof")
	}
}
