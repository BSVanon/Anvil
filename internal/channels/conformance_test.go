package channels

import (
	"encoding/hex"
	"testing"

	internals "github.com/BSVanon/Anvil/internal/spv"
	sdkspv "github.com/bsv-blockchain/go-sdk/spv"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

// Draft conformance runs over the fake chain (fixture: deposit 10 000, fee
// 100, L = 150, M = 10, so the close is due at 140).

// C1 + C2: open, N updates, a restart between the updates and the close, and
// the close still closes at the due height with the latest split: the due
// index is rebuilt from the stored records, not from memory.
func TestC2RestartBetweenUpdatesAndCloseStillCloses(t *testing.T) {
	f := activeChannelFixture(t)
	f.accept(1, 100)
	f.accept(2, 250)

	restarted, err := NewService(f.ctx, f.service.config, f.store, f.nodeWallet, f.chain, f.proofs)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.AcceptUpdate(f.ctx, Update{ChannelID: f.channelID, Sequence: 3, Amount: 300, Signature: f.signature(300)}); err != nil {
		t.Fatalf("update after restart: %v", err)
	}
	broadcaster := &fakeBroadcaster{}
	scheduler := NewScheduler(restarted, broadcaster, SchedulerOptions{})
	f.chain.height = 139
	scheduler.Pass(f.ctx)
	if record, _ := f.store.Get(f.channelID); record.State != StateActive || broadcaster.count() != 0 {
		t.Fatalf("before the due height: %s, %d broadcasts", record.State, broadcaster.count())
	}
	f.chain.height = 140
	scheduler.Pass(f.ctx)
	record, _ := f.store.Get(f.channelID)
	if record.State != StateClosing || broadcaster.count() != 1 || record.CloseBroadcastHeight != 140 {
		t.Fatalf("at the due height after restart: %s, %d broadcasts, height %d", record.State, broadcaster.count(), record.CloseBroadcastHeight)
	}
	closeTx, err := transaction.NewTransactionFromBytes(broadcaster.raws[0])
	if err != nil {
		t.Fatal(err)
	}
	if len(closeTx.Outputs) != 2 || closeTx.Outputs[0].Satoshis != 300 || closeTx.Outputs[1].Satoshis != 10_000-100-300 {
		t.Fatalf("close outputs = %v, want 300 and 9600", closeTx.Outputs)
	}
	spendsDeposit(t, f, closeTx)
}

// C12: a close at the margin and the payer's refund at L + 1 spend the same
// deposit; the close is broadcast first (at L − M) and the refund cannot be
// valid before L, so the node's close wins the window.
func TestC12CloseAtTheMarginPrecedesRefundAtLockPlusOne(t *testing.T) {
	f, scheduler, broadcaster, _ := scheduledFixture(t)
	f.accept(1, 100)
	f.chain.height = f.record.RefundLockTime - uint32(f.service.config.CloseMarginBlocks)
	scheduler.Pass(f.ctx)
	record, _ := f.store.Get(f.channelID)
	if record.State != StateClosing || broadcaster.count() != 1 || record.CloseBroadcastHeight != 140 {
		t.Fatalf("close at the margin: %s, %d broadcasts, height %d", record.State, broadcaster.count(), record.CloseBroadcastHeight)
	}
	closeTx, err := transaction.NewTransactionFromBytes(broadcaster.raws[0])
	if err != nil {
		t.Fatal(err)
	}
	spendsDeposit(t, f, closeTx)

	// The payer assembles the refund: its own signature plus the node's stored one.
	refund, err := refundFor(record)
	if err != nil {
		t.Fatal(err)
	}
	digest, _ := SignatureHashFor(refund)
	nodeSig, _ := hex.DecodeString(record.RefundSignature)
	result, err := f.payerWallet.CreateSignature(f.ctx, wallet.CreateSignatureArgs{EncryptionArgs: keyArgs(f.channelID, f.nodeID, true), HashToDirectlySign: digest}, Originator)
	if err != nil {
		t.Fatal(err)
	}
	payerDER, _ := result.Signature.ToDER()
	unlock, err := ChannelUnlockingScript(append(payerDER, byte(SignatureHash)), nodeSig)
	if err != nil {
		t.Fatal(err)
	}
	refund.Inputs[0].UnlockingScript = unlock

	if closeTx.Inputs[0].SourceTXID.String() != refund.Inputs[0].SourceTXID.String() || closeTx.Inputs[0].SourceTxOutIndex != refund.Inputs[0].SourceTxOutIndex {
		t.Fatal("the close and the refund do not spend the same deposit output")
	}
	if valid, _ := sdkspv.Verify(f.ctx, refund, f.chain, nil); valid {
		t.Fatal("the refund verified at the margin, before L")
	}
	f.chain.height = record.RefundLockTime + 1
	if valid, err := sdkspv.Verify(f.ctx, refund, f.chain, nil); err != nil || !valid {
		t.Fatalf("the refund does not verify at L + 1: valid=%v err=%v", valid, err)
	}
	if record.CloseBroadcastHeight >= record.RefundLockTime {
		t.Fatalf("the close went out at %d, not before L = %d", record.CloseBroadcastHeight, record.RefundLockTime)
	}
	// At L + 1 the scheduler still has only the close to send: the same bytes, never the refund.
	scheduler.Pass(f.ctx)
	for _, raw := range broadcaster.raws {
		if string(raw) != string(broadcaster.raws[0]) {
			t.Fatal("the scheduler broadcast something other than the close")
		}
	}
}

// C14: a reorganisation that drops the deposit stops credit; a later update is
// refused until the deposit reconfirms, then credit and updates resume.
func TestC14ReorgDropsDepositStopsCreditUntilReconfirmed(t *testing.T) {
	f := activeChannelFixture(t)
	f.accept(1, 100)

	delete(f.chain.roots, 90) // the block with the deposit is gone
	f.proofs.status = &internals.TxStatusResult{Found: true, Mined: false}
	if _, err := f.service.AcceptUpdate(f.ctx, Update{ChannelID: f.channelID, Sequence: 2, Amount: 200, Signature: f.signature(200)}); ErrorCode(err) != CodeNotCredited {
		t.Fatalf("update after the reorg = %v, want not-credited", err)
	}
	if _, err := f.service.Credit(f.ctx, f.channelID); ErrorCode(err) != CodeNotCredited {
		t.Fatalf("credit while unconfirmed = %v, want not-credited", err)
	}
	if record, _ := f.store.Get(f.channelID); record.State != StateAwaitingConfirmation || record.LastSequence != 1 || record.LastAmount != 100 {
		t.Fatalf("after the reorg: %s seq %d amount %d", record.State, record.LastSequence, record.LastAmount)
	}

	// The deposit reconfirms in block 95.
	setProof(f.deposit, 95)
	beef, err := f.deposit.AtomicBEEF(false)
	if err != nil {
		t.Fatal(err)
	}
	f.chain.roots[95] = *f.deposit.TxID()
	f.proofs.beef = beef
	f.proofs.status = &internals.TxStatusResult{Found: true, Mined: true, BlockHeight: 95}
	record, err := f.service.Credit(f.ctx, f.channelID)
	if err != nil || record.State != StateActive {
		t.Fatalf("credit after reconfirmation: %v, state %s", err, record.State)
	}
	if _, err := f.service.AcceptUpdate(f.ctx, Update{ChannelID: f.channelID, Sequence: 2, Amount: 200, Signature: f.signature(200)}); err != nil {
		t.Fatalf("update after reconfirmation: %v", err)
	}
	if record, _ := f.store.Get(f.channelID); record.LastSequence != 2 || record.LastAmount != 200 {
		t.Fatalf("after reconfirmation: seq %d amount %d", record.LastSequence, record.LastAmount)
	}
}
