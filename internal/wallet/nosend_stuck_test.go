package wallet

import (
	"fmt"
	"maps"
	"reflect"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/brc29"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

type noSendConflict struct {
	a, b        *noSendLifecycle
	aID, bID    uint
	fundingTier wdk.UTXOStatus
}

func (f *noSendLifecycle) storedAction(t *testing.T) *entity.Transaction {
	t.Helper()
	rows, err := f.wallet.provider.TransactionEntity().Read().TxID().Equals(f.signed.Txid.String()).Find(f.ctx)
	if err != nil || len(rows) != 1 {
		t.Fatalf("stored action: %d rows, error=%v", len(rows), err)
	}
	return rows[0]
}

func (f *noSendLifecycle) createExplicitReplacement(t *testing.T, input *entity.Output, beef []byte) (*sdk.CreateActionResult, error) {
	t.Helper()
	txid, err := chainhash.NewHashFromHex(f.funding)
	if err != nil {
		t.Fatal(err)
	}
	noSend, sign := true, false
	return f.wallet.inner.CreateAction(f.ctx, sdk.CreateActionArgs{
		Description: "Build replacement advert",
		InputBEEF:   beef,
		Inputs: []sdk.CreateActionInput{{
			Outpoint: transaction.Outpoint{Txid: *txid, Index: input.Vout}, InputDescription: "Same funding output",
			UnlockingScriptLength: 108,
		}},
		Outputs: []sdk.CreateActionOutput{{
			LockingScript: []byte{script.OpFALSE, script.OpRETURN, 1, 43},
			Satoshis:      11, OutputDescription: "replacement advert",
		}},
		Options: &sdk.CreateActionOptions{NoSend: &noSend, SignAndProcess: &sign},
	}, "anvil")
}

func buildNoSendConflict(t *testing.T, a *noSendLifecycle, fundingTier wdk.UTXOStatus) noSendConflict {
	t.Helper()
	aid := a.signed.Txid.String()
	original, known, change := a.storedAction(t), a.known(t, aid), a.changes(t, aid)
	pair := noSendConflict{a: a, aID: original.ID, fundingTier: fundingTier}
	pair.requireState(t, &pair.aID, noSendParked, noSendState{})
	input := a.changes(t, a.funding)[0]
	fundingBeef, err := a.wallet.provider.GetBeefForTransaction(a.ctx, a.funding, wdk.StorageGetBeefOptions{})
	if err != nil {
		t.Fatal(err)
	}
	beef, err := fundingBeef.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	if len(a.raw.Inputs) != 1 || a.raw.Inputs[0].SourceTXID.String() != a.funding || a.raw.Inputs[0].SourceTxOutIndex != input.Vout {
		t.Fatal("A must have exactly one input, F")
	}

	result, err := a.createExplicitReplacement(t, input, beef)
	want := fmt.Sprintf("output %s.%d is not spendable", a.funding, input.Vout)
	if err == nil || !strings.Contains(err.Error(), want) || result != nil {
		t.Fatalf("explicit create while A claims F: result=%+v error=%v, want %q", result, err, want)
	}
	t.Logf("explicit create while A claims F: %v", err)
	rows, err := a.wallet.provider.TransactionEntity().Read().IsOutgoing().Equals(true).Find(a.ctx)
	if err != nil || len(rows) != 1 || rows[0].ID != original.ID {
		t.Fatalf("explicit refusal left an outgoing action: count=%d error=%v", len(rows), err)
	}
	pair.requireState(t, &pair.aID, noSendParked, noSendState{})

	a.releaseStuckFunding(t, original.ID, input)
	pair.requireState(t, nil, noSendParked, noSendState{})

	result, err = a.createExplicitReplacement(t, input, beef)
	if err != nil || result == nil || result.SignableTransaction == nil {
		t.Fatalf("explicit create after release: result=%+v error=%v", result, err)
	}
	b := *a
	b.ref = result.SignableTransaction.Reference
	unsigned, err := transaction.NewTransactionFromBEEF(result.SignableTransaction.Tx)
	if err != nil || unsigned == nil {
		t.Fatalf("parse unsigned B: %v", err)
	}
	pair.requireSameInput(t, unsigned, input)
	key, err := ec.PrivateKeyFromWif(testWIF)
	if err != nil {
		t.Fatal(err)
	}
	sender, err := ec.PublicKeyFromString(*input.SenderIdentityKey)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := brc29.Unlock(sender, brc29.KeyID{
		DerivationPrefix: *input.DerivationPrefix, DerivationSuffix: *input.DerivationSuffix,
	}, key)
	if err != nil {
		t.Fatal(err)
	}
	unsigned.Inputs[0].SetSourceTxOutput(&transaction.TransactionOutput{
		Satoshis: uint64(input.Satoshis), LockingScript: script.NewFromBytes(input.LockingScript),
	})
	unlocking, err := unlock.Sign(unsigned, 0)
	if err != nil {
		t.Fatal(err)
	}
	noSend := true
	b.signed, err = b.wallet.inner.SignAction(b.ctx, sdk.SignActionArgs{
		Reference: b.ref, Spends: map[uint32]sdk.SignActionSpend{0: {UnlockingScript: *unlocking}},
		Options: &sdk.SignActionOptions{NoSend: &noSend},
	}, "anvil")
	if err != nil || b.signed == nil {
		t.Fatalf("sign replacement: result=%+v error=%v", b.signed, err)
	}
	b.raw, err = transaction.NewTransactionFromBEEF(b.signed.Tx)
	if err != nil || b.raw == nil || *b.raw.TxID() != b.signed.Txid || b.signed.Txid == a.signed.Txid {
		t.Fatalf("signed BEEF for distinct B: %v", err)
	}
	pair.requireSameInput(t, b.raw, input)
	pair.b, pair.bID = &b, b.storedAction(t).ID
	pair.requireState(t, &pair.bID, noSendParked, noSendParked)
	a.requireFunding(t, false, "")
	if !reflect.DeepEqual(original, a.storedAction(t)) || !reflect.DeepEqual(known, a.known(t, aid)) ||
		!reflect.DeepEqual(change, a.changes(t, aid)) {
		t.Fatal("building B changed A's action, signed transaction/proof request, or change rows")
	}
	a.requirePosts(t, 0)
	return pair
}

func (f *noSendLifecycle) releaseStuckFunding(t *testing.T, actionID uint, funding *entity.Output) {
	t.Helper()
	// Use the toolbox repository operation used inside AbortAction, by itself.
	// It releases every input with SpentBy == A.ID, so this test first proves that is only F.
	claimed, err := f.wallet.provider.OutputsEntity().Read().SpentBy().Equals(actionID).Find(f.ctx)
	if err != nil || len(claimed) != 1 || claimed[0].ID != funding.ID {
		t.Fatalf("A must claim only F: count=%d error=%v", len(claimed), err)
	}
	if err := f.wallet.provider.Database.CreateRepositories().Outputs.RecreateSpentOutputs(f.ctx, actionID); err != nil {
		t.Fatal(err)
	}
}

func (p noSendConflict) requireSameInput(t *testing.T, tx *transaction.Transaction, funding *entity.Output) {
	t.Helper()
	if len(tx.Inputs) != 1 || tx.Inputs[0].SourceTXID.String() != p.a.funding || tx.Inputs[0].SourceTxOutIndex != funding.Vout {
		t.Fatal("B must spend exactly F")
	}
}

func (p noSendConflict) requireState(t *testing.T, spender *uint, aState, bState noSendState) {
	t.Helper()
	input := p.a.changes(t, p.a.funding)[0]
	p.a.requireInput(t, input, spender == nil)
	if spender != nil && *input.SpentBy != *spender {
		t.Fatalf("funding claim points to action %d, want %d", *input.SpentBy, *spender)
	}
	listed := p.a.requireActionChange(t, aState)
	if p.b != nil {
		maps.Copy(listed, p.b.requireActionChange(t, bState))
	}
	if spender == nil {
		utxos, err := p.a.wallet.provider.UserUTXOEntity().Read().OutputID().Equals(input.ID).Find(p.a.ctx)
		if err != nil || len(utxos) != 1 || utxos[0].Status != p.fundingTier {
			t.Fatalf("restored funding UTXO: %+v error=%v, want tier=%s", utxos, err, p.fundingTier)
		}
		listed[fmt.Sprintf("%s.%d", p.a.funding, input.Vout)] = uint64(input.Satoshis)
	}
	p.a.requireListed(t, listed)
}

var noSendConflictFailed = noSendState{
	action: wdk.TxStatusFailed, request: wdk.ProvenTxStatusDoubleSpend, failedChange: true,
}

var noSendConflictAborted = noSendState{
	action: wdk.TxStatusAborted, request: wdk.ProvenTxStatusInvalid,
}

func (f *noSendLifecycle) requireProofMerge(t *testing.T) {
	t.Helper()
	id := f.storedAction(t).ID
	f.internalizeChange(t, f.stuckProvenBeef(t), f.changes(t, f.signed.Txid.String())[0])
	if f.storedAction(t).ID != id {
		t.Fatal("proof merge changed the action row identity")
	}
}

func (f *noSendLifecycle) stuckProvenBeef(t *testing.T) []byte {
	t.Helper()
	proof, err := f.network.MerklePath(f.ctx, f.signed.Txid.String())
	if err != nil {
		t.Fatal(err)
	}
	raw := *f.raw
	raw.MerklePath = proof.MerklePath
	proven, err := raw.AtomicBEEF(false)
	if err != nil {
		t.Fatal(err)
	}
	return proven
}

func (f *noSendLifecycle) failStuckConflict(t *testing.T, winner *noSendLifecycle) {
	t.Helper()
	winnerID, loserID := winner.signed.Txid.String(), f.signed.Txid.String()
	status, err := f.network.GetStatusForTxIDs(f.ctx, []string{winnerID, loserID})
	if err != nil || len(status.Results) != 2 || status.Results[0].TxID != winnerID ||
		status.Results[0].Depth == nil || *status.Results[0].Depth != 6 ||
		status.Results[1].TxID != loserID || status.Results[1].Status != wdk.ResultStatusForTxIDNotFound.String() {
		t.Fatalf("expected a winner at depth six and an absent loser: status=%+v error=%v", status, err)
	}
	for range 2 {
		_, err := f.wallet.provider.ProcessExternalTxStatusUpdate(f.ctx, wdk.BroadcastStatusEvent{
			TxID: loserID, Status: reconcileStatusDoubleSpend, CompetingTxs: []string{winnerID},
		})
		if err != nil || f.known(t, loserID).Status != wdk.ProvenTxStatusDoubleSpend {
			t.Fatalf("double-spend event did not retire loser: %v", err)
		}
	}
}

func (f *noSendLifecycle) abortStuckAction(t *testing.T) {
	t.Helper()
	result, err := f.wallet.inner.AbortAction(f.ctx, sdk.AbortActionArgs{Reference: f.ref}, "anvil")
	if err != nil || result == nil || !result.Aborted {
		t.Fatalf("abort result=%+v error=%v", result, err)
	}
}

func (f *noSendLifecycle) requireAbortedProofRefused(t *testing.T) {
	t.Helper()
	proven := f.stuckProvenBeef(t)
	result, err := f.wallet.inner.InternalizeAction(f.ctx,
		f.internalizeChangeArgs(t, proven, f.changes(t, f.signed.Txid.String())[0]), "anvil")
	if err == nil || !strings.Contains(err.Error(), `target transaction of internalizeAction has invalid status: "aborted"`) || result != nil {
		t.Fatalf("aborted A proof import: result=%+v error=%v", result, err)
	}
	t.Logf("aborted A proof import: %v", err)
}

func (f *noSendLifecycle) mineStuckFixture(t *testing.T) {
	t.Helper()
	if err := f.network.broadcast(f.raw.Bytes()); err != nil {
		t.Fatal(err)
	}
	f.network.mine(t, &f.signed.Txid)
	f.network.mu.Lock()
	f.network.tip += 5
	f.network.mu.Unlock()
}

var noSendStuckScenarios = []struct {
	name  string
	aWins bool
	abort bool
}{
	{name: "B-wins-status"},
	{name: "B-wins-abort", abort: true},
	{name: "A-wins-status", aWins: true},
	{name: "A-wins-abort", aWins: true, abort: true},
}

func (p noSendConflict) settle(t *testing.T, aWins, abort bool) {
	t.Helper()
	if aWins {
		p.a.requireProofMerge(t)
		p.requireState(t, &p.bID, noSendMined, noSendParked)
		if abort {
			p.b.abortStuckAction(t)
			p.requireState(t, nil, noSendMined, noSendConflictAborted)
		} else {
			p.b.failStuckConflict(t, p.a)
			p.requireState(t, &p.bID, noSendMined, noSendConflictFailed)
			p.a.requireFunding(t, true, p.a.signed.Txid.String())
		}
	} else {
		p.b.requireProofMerge(t)
		p.requireState(t, &p.bID, noSendParked, noSendMined)
		if abort {
			p.a.abortStuckAction(t)
			p.requireState(t, &p.bID, noSendConflictAborted, noSendMined)
		} else {
			p.a.failStuckConflict(t, p.b)
			p.requireState(t, &p.bID, noSendConflictFailed, noSendMined)
		}
		p.a.requireFunding(t, true, p.b.signed.Txid.String())
	}
	p.a.requirePosts(t, 0)
}

func TestNoSendStuckSettlement(t *testing.T) {
	for _, scenario := range noSendStuckScenarios {
		t.Run(scenario.name, func(t *testing.T) {
			a := prepareExternalNoSend(t, true)
			a.network.script(nil, wdk.ResultStatusForTxIDNotFound)
			pair := buildNoSendConflict(t, a, wdk.UTXOStatusUnproven)
			winner := pair.b
			if scenario.aWins {
				winner = a
			}
			winner.mineStuckFixture(t)
			pair.settle(t, scenario.aWins, scenario.abort)
		})
	}
}

func TestNoSendStuckAbortedProofMerge(t *testing.T) {
	a := prepareExternalNoSend(t, false)
	a.abortStuckAction(t)
	a.mineStuckFixture(t)
	a.requireAbortedProofRefused(t)
	want := noSendConflictAborted
	want.inputFree, want.balance = true, "funding"
	a.requireState(t, want)
	a.requireFunding(t, true, a.funding)
	a.requirePosts(t, 0)
}

func (p noSendConflict) requireProofAfterRelease(t *testing.T) {
	t.Helper()
	p.a.requireProofMerge(t)
	p.requireState(t, nil, noSendMined, noSendState{})
	p.a.requirePosts(t, 0)
}

func TestNoSendStuckProofAfterReleaseBeforeReplacement(t *testing.T) {
	a := prepareExternalNoSend(t, false)
	pair := noSendConflict{a: a, aID: a.storedAction(t).ID, fundingTier: wdk.UTXOStatusUnproven}
	a.releaseStuckFunding(t, pair.aID, a.changes(t, a.funding)[0])
	a.mineStuckFixture(t)
	pair.requireProofAfterRelease(t)
}
