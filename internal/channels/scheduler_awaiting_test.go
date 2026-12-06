package channels

import (
	"bytes"
	"encoding/hex"
	"testing"

	internals "github.com/BSVanon/Anvil/internal/spv"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// assertLatestSplit decodes a broadcast close and checks that it is the §4.4
// split for amount: the node amount to N's script, the payer's change to P's
// script, spending the deposit, and that it is the stored close.
func assertLatestSplit(t *testing.T, raw []byte, record *Record, amount uint64) {
	t.Helper()
	closeTx, err := transaction.NewTransactionFromBytes(raw)
	if err != nil {
		t.Fatalf("decode broadcast close: %v", err)
	}
	payerKey, _ := hex.DecodeString(record.PayerKey)
	nodeKey, _ := hex.DecodeString(record.NodeKey)
	payerScript, _ := P2PKHScript(payerKey)
	nodeScript, _ := P2PKHScript(nodeKey)
	if len(closeTx.Outputs) != 2 || closeTx.Outputs[0].Satoshis != amount || !bytes.Equal(*closeTx.Outputs[0].LockingScript, *nodeScript) ||
		closeTx.Outputs[1].Satoshis != record.DepositValue-record.Fee-amount || !bytes.Equal(*closeTx.Outputs[1].LockingScript, *payerScript) {
		t.Fatalf("broadcast close is not the split for %d (node %d to N, change to P): %+v", amount, amount, closeTx.Outputs)
	}
	if len(closeTx.Inputs) != 1 || closeTx.Inputs[0].SourceTXID.String() != record.DepositTxID || closeTx.TxID().String() != record.CloseTxID {
		t.Fatalf("broadcast close does not spend the deposit as the stored close %s: %+v", record.CloseTxID, closeTx)
	}
}

// deactivateByHeaderLoss moves an active channel to awaiting-confirmation the
// way a reorg does: one paid request while the proof's root is not on the
// node's header chain. The headers are sane again afterwards.
func (f *channelFixture) deactivateByHeaderLoss(seq, amount uint64) {
	f.t.Helper()
	f.chain.reject = true
	_, err := f.service.AcceptUpdate(f.ctx, Update{ChannelID: f.channelID, Sequence: seq, Amount: amount, Signature: f.signature(amount)})
	f.chain.reject = false
	if ErrorCode(err) != CodeNotCredited {
		f.t.Fatalf("update while the proof left the headers = %v, want not-credited", err)
	}
	if record, _ := f.store.Get(f.channelID); record.State != StateAwaitingConfirmation {
		f.t.Fatalf("after the header loss: state %s", record.State)
	}
}

// CH2-C1 (review F1): a channel with an accepted update that left the active
// state is still closed at L − M from the stored latest split, whether or not
// the deposit re-credits, and a restarted node does the same from the record.
func TestSchedulerClosesAnAwaitingChannelWithAnUpdate(t *testing.T) {
	t.Run("re-credited from the kept proof", func(t *testing.T) {
		f, scheduler, broadcaster, _ := scheduledFixture(t)
		f.accept(1, 100)
		f.deactivateByHeaderLoss(2, 200)
		record, _ := f.store.Get(f.channelID)
		if len(record.ConfirmationBEEF) == 0 || !record.Confirmed || record.LastSequence != 1 {
			t.Fatalf("the proof was not kept through the deactivation: %d bytes, confirmed %v, seq %d", len(record.ConfirmationBEEF), record.Confirmed, record.LastSequence)
		}
		if counts := f.service.DoctorCounts(f.ctx); counts.AwaitingRecheck != 1 || counts.AwaitingWithUpdate != 1 || counts.Overdue != 0 {
			t.Fatalf("doctor counts while awaiting = %+v", counts)
		}
		f.chain.height = 139
		scheduler.Pass(f.ctx)
		record, _ = f.store.Get(f.channelID)
		if record.State != StateActive || broadcaster.count() != 0 || scheduler.Health().Pending != 1 {
			t.Fatalf("before the due height: state %s, %d broadcasts, health %+v", record.State, broadcaster.count(), scheduler.Health())
		}
		f.chain.height = 140
		scheduler.Pass(f.ctx)
		record, _ = f.store.Get(f.channelID)
		if record.State != StateClosing || broadcaster.count() != 1 {
			t.Fatalf("at the due height: state %s, %d broadcasts", record.State, broadcaster.count())
		}
		assertLatestSplit(t, broadcaster.raws[0], record, 100)
	})
	t.Run("credit never returns", func(t *testing.T) {
		f, scheduler, broadcaster, _ := scheduledFixture(t)
		f.accept(1, 100)
		f.deactivateByHeaderLoss(2, 200)
		delete(f.chain.roots, 90)                                 // the kept proof does not verify
		f.proofs.status = &internals.TxStatusResult{Found: false} // and the status source has nothing
		for _, height := range []uint32{139, 139} {
			f.chain.height = height
			scheduler.Pass(f.ctx)
		}
		record, _ := f.store.Get(f.channelID)
		if record.State != StateAwaitingConfirmation || broadcaster.count() != 0 || scheduler.Health().Pending != 1 {
			t.Fatalf("before the due height: state %s, %d broadcasts, health %+v", record.State, broadcaster.count(), scheduler.Health())
		}
		f.chain.height = 140
		if counts := f.service.DoctorCounts(f.ctx); counts.Overdue != 1 || counts.AwaitingWithUpdate != 1 {
			t.Fatalf("doctor counts at the due height = %+v", counts)
		}
		scheduler.Pass(f.ctx)
		record, _ = f.store.Get(f.channelID)
		if record.State != StateClosing || broadcaster.count() != 1 || scheduler.Health().Unconfirmed != 1 {
			t.Fatalf("at the due height: state %s, %d broadcasts, health %+v", record.State, broadcaster.count(), scheduler.Health())
		}
		assertLatestSplit(t, broadcaster.raws[0], record, 100)
		if counts := f.service.DoctorCounts(f.ctx); counts.Overdue != 0 || counts.AwaitingWithUpdate != 0 {
			t.Fatalf("doctor counts after the close = %+v", counts)
		}
		scheduler.Pass(f.ctx)
		if broadcaster.count() != 1 {
			t.Fatalf("a second pass in the same block rebroadcast: %d", broadcaster.count())
		}
		if _, err := f.service.AcceptUpdate(f.ctx, Update{ChannelID: f.channelID, Sequence: 2, Amount: 200, Signature: f.signature(200)}); ErrorCode(err) != CodeClosed {
			t.Fatalf("update after the close = %v, want closed", err)
		}

		restarted, err := NewService(f.ctx, f.service.config, f.store, f.nodeWallet, f.chain, f.proofs)
		if err != nil {
			t.Fatal(err)
		}
		again := &fakeBroadcaster{}
		resumed := NewScheduler(restarted, again, SchedulerOptions{})
		f.chain.height = 151 // past L: the payer's refund is valid, the close must still go out
		resumed.Pass(f.ctx)
		if again.count() != 1 || !bytes.Equal(again.raws[0], broadcaster.raws[0]) {
			t.Fatalf("after restart: %d broadcasts, same bytes %v", again.count(), again.count() == 1 && bytes.Equal(again.raws[0], broadcaster.raws[0]))
		}
	})
	t.Run("deactivated before any pass, closed by a restarted node", func(t *testing.T) {
		f, _, _, _ := scheduledFixture(t)
		f.accept(1, 100)
		f.deactivateByHeaderLoss(2, 200)
		delete(f.chain.roots, 90)
		f.proofs.status = &internals.TxStatusResult{Found: false}
		restarted, err := NewService(f.ctx, f.service.config, f.store, f.nodeWallet, f.chain, f.proofs)
		if err != nil {
			t.Fatal(err)
		}
		again := &fakeBroadcaster{}
		resumed := NewScheduler(restarted, again, SchedulerOptions{})
		f.chain.height = 151
		resumed.Pass(f.ctx)
		record, _ := f.store.Get(f.channelID)
		if record.State != StateClosing || again.count() != 1 {
			t.Fatalf("restarted node at L + 1: state %s, %d broadcasts", record.State, again.count())
		}
		assertLatestSplit(t, again.raws[0], record, 100)
	})
}

// CH2-C1: the operator's close and the payer's cooperative close work on an
// awaiting channel with an accepted update: the latest split goes out now.
func TestClosesOnAnAwaitingChannelBroadcastTheLatestSplit(t *testing.T) {
	t.Run("operator", func(t *testing.T) {
		f, _, broadcaster, _ := scheduledFixture(t)
		f.accept(1, 250)
		f.deactivateByHeaderLoss(2, 300)
		delete(f.chain.roots, 90)
		record, err := f.service.OperatorClose(f.ctx, f.channelID)
		if err != nil || record.State != StateClosing || broadcaster.count() != 1 || record.CloseBroadcastHeight == 0 {
			t.Fatalf("operator close on an awaiting channel = %+v, %v, %d broadcasts", record, err, broadcaster.count())
		}
		assertLatestSplit(t, broadcaster.raws[0], record, 250)
		again, err := f.service.OperatorClose(f.ctx, f.channelID)
		if err != nil || again.CloseTxID != record.CloseTxID || broadcaster.count() != 1 {
			t.Fatalf("replay = %+v, %v, %d broadcasts", again, err, broadcaster.count())
		}
	})
	t.Run("cooperative", func(t *testing.T) {
		f, _, broadcaster, _ := scheduledFixture(t)
		f.accept(1, 250)
		f.deactivateByHeaderLoss(2, 300)
		delete(f.chain.roots, 90)
		record, err := f.service.CooperativeClose(f.ctx, CloseRequest{ChannelID: f.channelID, Seq: 1, CloseSig: f.closeSig(1)}, f.record.PayerIdentityKey)
		if err != nil || record.State != StateClosing || broadcaster.count() != 1 || record.CloseBroadcastHeight == 0 {
			t.Fatalf("cooperative close on an awaiting channel = %+v, %v, %d broadcasts", record, err, broadcaster.count())
		}
		assertLatestSplit(t, broadcaster.raws[0], record, 250)
	})
}
