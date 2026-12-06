package channels

import "testing"

// K5 (review probe): a funded awaiting-confirmation channel with no update
// accepts the payer's cooperative return.
func TestFundedAwaitingChannelCanReturnBeforeAnyUpdate(t *testing.T) {
	f := newChannelFixture(t, 1)
	f.fund()
	request := CloseRequest{ChannelID: f.channelID, Seq: 0, CloseSig: f.closeSig(0), ReturnSig: f.returnSig()}
	record, err := f.service.CooperativeClose(f.ctx, request, f.record.PayerIdentityKey)
	if err != nil {
		t.Fatalf("return on an awaiting channel with no update: %v", err)
	}
	if record.State != StateClosing && record.State != StateClosed {
		t.Fatalf("after the return: state %s", record.State)
	}
}

// K5: without returnSig the same channel still has nothing to close.
func TestPlainCloseOfAwaitingChannelWithNoUpdateStillRefused(t *testing.T) {
	g := newChannelFixture(t, 1)
	g.fund()
	plain := CloseRequest{ChannelID: g.channelID, Seq: 0, CloseSig: g.closeSig(0)}
	if _, err := g.service.CooperativeClose(g.ctx, plain, g.record.PayerIdentityKey); ErrorCode(err) != CodeNothingToClose {
		t.Fatalf("plain close of an awaiting channel with no update = %v, want nothing-to-close", err)
	}
}

// K5 (review probe): the operator can mark an awaiting channel holding an
// update for return, and the payer's return is then honoured.
func TestOperatorCanMarkAwaitingUpdatedChannelForReturn(t *testing.T) {
	f, _, _, _ := scheduledFixture(t)
	f.accept(1, 100)
	f.deactivateByHeaderLoss(2, 200)
	record, err := f.service.MarkReturn(f.ctx, f.channelID)
	if err != nil || !record.ReturnMarked || record.State != StateAwaitingConfirmation {
		t.Fatalf("mark return on an awaiting channel: %+v, %v", record, err)
	}
	request := CloseRequest{ChannelID: f.channelID, Seq: 1, CloseSig: f.closeSig(1), ReturnSig: f.returnSig()}
	closed, err := f.service.CooperativeClose(f.ctx, request, f.record.PayerIdentityKey)
	if err != nil || (closed.State != StateClosing && closed.State != StateClosed) {
		t.Fatalf("return of the marked awaiting channel: %v, %v", closed, err)
	}
}
