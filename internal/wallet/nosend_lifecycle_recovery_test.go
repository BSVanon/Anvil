package wallet

import (
	"testing"

	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/defs"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

func TestNoSendLifecycleRefusedUnfailWithoutProof(t *testing.T) {
	f := prepareExternalNoSend(t, false)
	f.network.script([]noSendPostAnswer{noSendRefused}, wdk.ResultStatusForTxIDKnown)
	if _, err := f.sendWith(); err == nil {
		t.Fatal("expected a refusal")
	}
	f.requireState(t, noSendState{action: wdk.TxStatusFailed, request: wdk.ProvenTxStatusInvalid})
	if _, err := f.wallet.inner.ListFailedActions(f.ctx, sdk.ListActionsArgs{}, true, "anvil"); err != nil {
		t.Fatal(err)
	}
	f.requireState(t, noSendState{action: wdk.TxStatusFailed, request: wdk.ProvenTxStatusUnfail})
	f.tick(t, true)
	released := noSendState{
		action: wdk.TxStatusFailed, request: wdk.ProvenTxStatusInvalid,
		inputFree: true, balance: "funding",
	}
	f.requireState(t, released)
	f.requireFunding(t, true, f.funding)
	f.network.mine(t, &f.signed.Txid)
	f.tick(t, true)
	f.requireState(t, released)
	f.requirePosts(t, 1)
}

func TestNoSendLifecycleAcceptedProofTimeoutRequeues(t *testing.T) {
	f := prepareExternalNoSend(t, false)
	f.network.script([]noSendPostAnswer{noSendAlreadyKnown}, wdk.ResultStatusForTxIDKnown)
	if _, err := f.sendWith(); err != nil {
		t.Fatal(err)
	}
	f.requireState(t, noSendSent)
	f.network.script(nil, wdk.ResultStatusForTxIDNotFound)
	// The post itself consumed the first attempt. A new block on each tick
	// makes the proof check eligible and the status miss counts as an attempt.
	for tick := uint64(1); tick < defs.DefaultSynchronizeTxStatuses().MaxAttempts; tick++ {
		f.tick(t, false)
		f.requirePosts(t, 1)
	}
	queued := noSendState{
		action: wdk.TxStatusSending, request: wdk.ProvenTxStatusUnsent,
		changeUTXO: wdk.UTXOStatusSending, balance: "change",
	}
	f.requireState(t, queued)
	f.requireFunding(t, false, "")
	f.network.script([]noSendPostAnswer{noSendAlreadyKnown}, wdk.ResultStatusForTxIDKnown)
	f.tick(t, false)
	f.requirePosts(t, 2)
	queued.request = wdk.ProvenTxStatusUnmined
	f.requireState(t, queued)
	f.network.mine(t, &f.signed.Txid)
	f.tick(t, false)
	f.requireState(t, noSendMined)
	f.requirePosts(t, 2)
}

func TestNoSendLifecycleInternalizeWithProof(t *testing.T) {
	f := prepareExternalNoSend(t, true)
	f.network.mine(t, &f.signed.Txid)
	proof, err := f.network.MerklePath(f.ctx, f.signed.Txid.String())
	if err != nil {
		t.Fatal(err)
	}
	f.raw.MerklePath = proof.MerklePath
	proven, err := f.raw.AtomicBEEF(false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.wallet.inner.InternalizeAction(f.ctx, sdk.InternalizeActionArgs{
		Tx: proven, Description: "Import without an output spec",
	}, "anvil"); err == nil {
		t.Fatal("expected validation to reject an empty output list")
	}
	f.requireState(t, noSendParked)
	change := f.changes(t, f.signed.Txid.String())[0]
	f.internalizeChange(t, proven, change)
	f.requireState(t, noSendMined)
	f.requireFunding(t, true, f.signed.Txid.String())
	f.tick(t, true)
	f.requireState(t, noSendMined)
	f.requirePosts(t, 0)
}
