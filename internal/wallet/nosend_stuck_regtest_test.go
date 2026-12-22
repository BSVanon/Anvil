package wallet

import (
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

func TestNoSendStuckRegtest(t *testing.T) {
	bin := requireNoSendRegtestBin(t)
	for _, scenario := range noSendStuckScenarios {
		t.Run(scenario.name, func(t *testing.T) {
			rpc := startNoSendRegtest(t, bin)
			a := openNoSendLifecycle(t)
			miner := fundNoSendRegtest(t, rpc, a)
			a.build(t)
			rpc.mine(t, "3", miner)
			rpc.requireNoSendAbsent(t, a.signed.Txid.String())
			a.network.script(nil, wdk.ResultStatusForTxIDNotFound)
			pair := buildNoSendConflict(t, a, wdk.UTXOStatusMined)
			rpc.requireNoSendAbsent(t, pair.b.signed.Txid.String())

			winner, loser := pair.b, a
			if scenario.aWins {
				winner, loser = a, pair.b
			}
			rpc.mineStuckWinner(t, winner, miner)
			rpc.requireNoSendAbsent(t, loser.signed.Txid.String())
			pair.settle(t, scenario.aWins, scenario.abort)
			rpc.requireStuckCoinSpent(t, a.funding, a.raw.Inputs[0].SourceTxOutIndex)

			if scenario.aWins && scenario.abort {
				// The wallet has resurrected F even though the active chain spent it.
				return
			}
			// The node validates a new spend of the winner's mined change.
			changeSpend := *winner
			changeSpend.funding = winner.signed.Txid.String()
			changeSpend.buildFollowup(t)
			rpc.mineStuckWinner(t, &changeSpend, miner)
		})
	}
	t.Run("aborted-A-mines", func(t *testing.T) {
		rpc := startNoSendRegtest(t, bin)
		a := openNoSendLifecycle(t)
		miner := fundNoSendRegtest(t, rpc, a)
		a.build(t)
		rpc.requireNoSendAbsent(t, a.signed.Txid.String())
		a.abortStuckAction(t)
		rpc.mineStuckWinner(t, a, miner)
		a.requireAbortedProofRefused(t)
		pair := noSendConflict{a: a, fundingTier: wdk.UTXOStatusMined}
		pair.requireState(t, nil, noSendConflictAborted, noSendState{})
		rpc.requireStuckCoinSpent(t, a.funding, a.raw.Inputs[0].SourceTxOutIndex)
		a.requireFunding(t, true, a.funding)
		a.requirePosts(t, 0)
	})
	t.Run("A-mines-between-release-and-replacement", func(t *testing.T) {
		rpc := startNoSendRegtest(t, bin)
		a := openNoSendLifecycle(t)
		miner := fundNoSendRegtest(t, rpc, a)
		a.build(t)
		pair := noSendConflict{a: a, aID: a.storedAction(t).ID, fundingTier: wdk.UTXOStatusMined}
		a.releaseStuckFunding(t, pair.aID, a.changes(t, a.funding)[0])
		rpc.mineStuckWinner(t, a, miner)
		pair.requireProofAfterRelease(t)
		rpc.requireStuckCoinSpent(t, a.funding, a.raw.Inputs[0].SourceTxOutIndex)
	})
}

func (r noSendRegtestRPC) requireNoSendAbsent(t *testing.T, txid string) {
	t.Helper()
	for _, method := range []string{"getmempoolentry", "getrawtransaction"} {
		_, err := r.call(t.Context(), method, txid)
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 5 || !strings.Contains(err.Error(), "error code: -5") {
			t.Fatalf("%s: tx %s must be absent on the isolated node: %v", method, txid, err)
		}
	}
}

func (r noSendRegtestRPC) requireStuckCoinSpent(t *testing.T, txid string, vout uint32) {
	t.Helper()
	if got := r.require(t, "gettxout", txid, fmt.Sprint(vout), "false"); got != "" && got != "null" {
		t.Fatalf("funding outpoint %s.%d remains unspent on chain: %s", txid, vout, got)
	}
}

func (r noSendRegtestRPC) mineStuckWinner(t *testing.T, f *noSendLifecycle, miner string) {
	t.Helper()
	txid := f.signed.Txid.String()
	if got := r.require(t, "sendrawtransaction", f.raw.Hex()); got != txid {
		t.Fatalf("node accepted %s, want %s", got, txid)
	}
	if got := r.require(t, "getrawtransaction", txid); got != f.raw.Hex() {
		t.Fatalf("mempool bytes differ for %s", txid)
	}
	if err := f.network.broadcast(f.raw.Bytes()); err != nil {
		t.Fatal(err)
	}
	block := r.mine(t, "6", miner)[0]
	proof := r.proof(t, block, txid)
	if r.require(t, "getblockhash", fmt.Sprint(proof.BlockHeader.Height)) != block {
		t.Fatalf("proof block %s is not on the active chain", block)
	}
	tip, err := strconv.ParseUint(r.require(t, "getblockcount"), 10, 32)
	if err != nil || uint32(tip) != proof.BlockHeader.Height+5 {
		t.Fatalf("tip=%d block=%d error=%v, want six confirmations", tip, proof.BlockHeader.Height, err)
	}
	f.recordRegtestProof(t, txid, proof, uint32(tip))
}
