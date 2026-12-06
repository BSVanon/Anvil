package channels

import (
	"bytes"
	"encoding/hex"
	"testing"

	"github.com/bsv-blockchain/go-sdk/script/interpreter"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

// returnSig is the payer's ALL|FORKID signature over the zero-amount split:
// one output, the payer's V − F (CH2-E, draft open question 2).
func (f *channelFixture) returnSig() string {
	f.t.Helper()
	record, _ := f.store.Get(f.channelID)
	payer, _ := hex.DecodeString(record.PayerKey)
	node, _ := hex.DecodeString(record.NodeKey)
	channelScript, _ := ChannelScript(payer, node)
	payerScript, _ := P2PKHScript(payer)
	split, err := BuildReturn(record.DepositTxID, record.DepositVout, record.DepositValue, record.Fee, channelScript, payerScript)
	if err != nil {
		f.t.Fatal(err)
	}
	digest, _ := SignatureHashFor(split)
	result, err := f.payerWallet.CreateSignature(f.ctx, wallet.CreateSignatureArgs{EncryptionArgs: keyArgs(f.channelID, f.nodeID, true), HashToDirectlySign: digest}, Originator)
	if err != nil {
		f.t.Fatal(err)
	}
	der, _ := result.Signature.ToDER()
	return hex.EncodeToString(append(der, byte(SignatureHash)))
}

// spendsDeposit runs the close's unlocking script against the 2-of-2 deposit.
func spendsDeposit(t *testing.T, f *channelFixture, closeTx *transaction.Transaction) {
	t.Helper()
	record, _ := f.store.Get(f.channelID)
	payer, _ := hex.DecodeString(record.PayerKey)
	node, _ := hex.DecodeString(record.NodeKey)
	channelScript, _ := ChannelScript(payer, node)
	closeTx.Inputs[0].SetSourceTxOutput(&transaction.TransactionOutput{Satoshis: record.DepositValue, LockingScript: channelScript})
	if err := interpreter.NewEngine().Execute(
		interpreter.WithTx(closeTx, 0, closeTx.Inputs[0].SourceTxOutput()),
		interpreter.WithForkID(), interpreter.WithAfterGenesis(),
	); err != nil {
		t.Fatalf("the close does not spend the deposit: %v", err)
	}
}

// Before any update, a close carrying returnSig gives the whole deposit back:
// one payer output of V − F, co-signed by the node, broadcast like a close,
// and the record moves closing → closed without a node output to insert.
func TestEarlyReturnBeforeAnyUpdateClosesWithOnePayerOutput(t *testing.T) {
	f, scheduler, broadcaster, _ := scheduledFixture(t)
	payer := f.record.PayerIdentityKey
	request := CloseRequest{ChannelID: f.channelID, Seq: 0, CloseSig: f.closeSig(0), ReturnSig: f.returnSig()}

	// A returnSig over anything but the zero-amount split is bad-signature.
	bad := request
	bad.ReturnSig = f.signature(100)
	if _, err := f.service.CooperativeClose(f.ctx, bad, payer); ErrorCode(err) != CodeBadSignature {
		t.Fatalf("returnSig over a paid split = %v, want bad-signature", err)
	}
	bad.ReturnSig = request.ReturnSig[:len(request.ReturnSig)-2] // no sighash byte
	if _, err := f.service.CooperativeClose(f.ctx, bad, payer); ErrorCode(err) != CodeBadSignature {
		t.Fatalf("returnSig without 0x41 = %v, want bad-signature", err)
	}
	bad.ReturnSig = "ZZ"
	if _, err := f.service.CooperativeClose(f.ctx, bad, payer); ErrorCode(err) != CodeMalformed {
		t.Fatalf("non-hex returnSig = %v, want malformed", err)
	}

	record, err := f.service.CooperativeClose(f.ctx, request, payer)
	if err != nil {
		t.Fatalf("early return: %v", err)
	}
	if record.State != StateClosing || broadcaster.count() != 1 || record.LastAmount != 0 || record.LastSequence != 0 {
		t.Fatalf("after the return: %s, %d broadcasts, seq %d amount %d", record.State, broadcaster.count(), record.LastSequence, record.LastAmount)
	}
	closeTx, err := transaction.NewTransactionFromHex(record.CloseTx)
	if err != nil {
		t.Fatal(err)
	}
	payerKey, _ := hex.DecodeString(record.PayerKey)
	payerScript, _ := P2PKHScript(payerKey)
	if len(closeTx.Outputs) != 1 || closeTx.Outputs[0].Satoshis != 10_000-100 || !bytes.Equal(*closeTx.Outputs[0].LockingScript, *payerScript) || closeTx.LockTime != 0 || closeTx.Inputs[0].SequenceNumber != FinalSequence {
		t.Fatalf("the return is not one payer output of V − F: %+v", closeTx.Outputs)
	}
	spendsDeposit(t, f, closeTx)
	if again, err := f.service.CooperativeClose(f.ctx, request, payer); err != nil || again.CloseTxID != record.CloseTxID || broadcaster.count() != 1 {
		t.Fatalf("replayed return = %+v, %v, %d broadcasts", again, err, broadcaster.count())
	}
	if _, err := f.service.AcceptUpdate(f.ctx, Update{ChannelID: f.channelID, Sequence: 1, Amount: 100, Signature: f.signature(100)}); ErrorCode(err) != CodeClosed {
		t.Fatalf("update after the return = %v, want closed", err)
	}
	// With the proof the return is closed; there is no node output, so the
	// earnings flag is set without a pot.
	f.proofs.beef = closeProof(t, f, 101)
	f.chain.height = 102
	scheduler.Pass(f.ctx)
	record, _ = f.store.Get(f.channelID)
	if record.State != StateClosed || !record.EarningsInserted {
		t.Fatalf("after the proof: %s, earnings inserted %v", record.State, record.EarningsInserted)
	}
	if health := scheduler.Health(); health.EarningsPending != 0 {
		t.Fatalf("health after a return: %+v", health)
	}
}

// With accepted updates a returnSig is honoured only once the operator marked
// the channel for return; unmarked, the close is the latest split (§7.2).
func TestReturnWithUpdatesNeedsTheOperatorMark(t *testing.T) {
	f, scheduler, broadcaster, _ := scheduledFixture(t)
	payer := f.record.PayerIdentityKey
	f.accept(1, 100)
	f.accept(2, 300)
	if _, err := f.service.MarkReturn(f.ctx, "41"); ErrorCode(err) != CodeUnknownChannel {
		t.Fatalf("mark of an unknown channel = %v", err)
	}
	// Unmarked: the latest split closes, even with a valid returnSig.
	record, err := f.service.CooperativeClose(f.ctx, CloseRequest{ChannelID: f.channelID, Seq: 2, CloseSig: f.closeSig(2), ReturnSig: f.returnSig()}, payer)
	if err != nil || record.State != StateClosing {
		t.Fatalf("unmarked close with returnSig = %+v, %v", record, err)
	}
	closeTx, _ := transaction.NewTransactionFromHex(record.CloseTx)
	if len(closeTx.Outputs) != 2 || closeTx.Outputs[0].Satoshis != 300 {
		t.Fatalf("unmarked close is not the latest split: %+v", closeTx.Outputs)
	}
	if _, err := f.service.MarkReturn(f.ctx, f.channelID); ErrorCode(err) != CodeClosed {
		t.Fatalf("mark of a closing channel = %v, want closed", err)
	}

	// A second channel: marked, the scheduler leaves it alone past L − M and
	// the payer's returnSig gives the whole deposit back.
	g := activeChannelFixture(t)
	NewScheduler(g.service, broadcaster, SchedulerOptions{}) // the fixture's own scheduler
	g.accept(1, 100)
	marked, err := g.service.MarkReturn(g.ctx, g.channelID)
	if err != nil || !marked.ReturnMarked || marked.State != StateActive {
		t.Fatalf("mark = %+v, %v", marked, err)
	}
	g.chain.height = 140
	g.service.scheduler.Pass(g.ctx)
	if stored, _ := g.store.Get(g.channelID); stored.State != StateActive || broadcaster.count() != 1 {
		t.Fatalf("the scheduler closed a return-marked channel: %s, %d broadcasts", stored.State, broadcaster.count())
	}
	// A returnSig over the paid split is refused on a marked channel too.
	if _, err := g.service.CooperativeClose(g.ctx, CloseRequest{ChannelID: g.channelID, Seq: 1, CloseSig: g.closeSig(1), ReturnSig: g.signature(100)}, g.record.PayerIdentityKey); ErrorCode(err) != CodeBadSignature {
		t.Fatalf("marked close with a paid-split returnSig = %v, want bad-signature", err)
	}
	returned, err := g.service.CooperativeClose(g.ctx, CloseRequest{ChannelID: g.channelID, Seq: 1, CloseSig: g.closeSig(1), ReturnSig: g.returnSig()}, g.record.PayerIdentityKey)
	if err != nil || returned.State != StateClosing || broadcaster.count() != 2 {
		t.Fatalf("marked return = %+v, %v, %d broadcasts", returned, err, broadcaster.count())
	}
	returnTx, _ := transaction.NewTransactionFromHex(returned.CloseTx)
	if len(returnTx.Outputs) != 1 || returnTx.Outputs[0].Satoshis != 10_000-100 {
		t.Fatalf("marked return is not the whole deposit: %+v", returnTx.Outputs)
	}
	spendsDeposit(t, g, returnTx)
	_ = scheduler
}
