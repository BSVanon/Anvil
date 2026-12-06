package channels

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-sdk/wallet"
)

// closeSig is the payer's §7.2 signature: strict DER, low S, no sighash
// byte, over the SHA-256 of the JCS close document.
func (f *channelFixture) closeSig(seq uint64) string {
	f.t.Helper()
	digest := sha256.Sum256(CloseSigningBytes(f.channelID, seq))
	result, err := f.payerWallet.CreateSignature(f.ctx, wallet.CreateSignatureArgs{EncryptionArgs: keyArgs(f.channelID, f.nodeID, true), HashToDirectlySign: digest[:]}, Originator)
	if err != nil {
		f.t.Fatal(err)
	}
	der, _ := result.Signature.ToDER()
	return hex.EncodeToString(der)
}

// The JCS bytes of the close document are fixed by the member order and the
// value types (draft §7.2): no whitespace, keys sorted, seq a plain integer.
func TestCloseSigningBytesAreTheJCSDocument(t *testing.T) {
	id := strings.Repeat("ab", 32)
	want := `{"channelId":"` + id + `","op":"close","protocol":"bsv-channel/v1","seq":7}`
	if got := string(CloseSigningBytes(id, 7)); got != want {
		t.Fatalf("signing bytes = %s, want %s", got, want)
	}
}

// C11: a cooperative close broadcasts the latest split before the answer and a
// replay answers the same txid; R17 (bad closeSig) and R18 (wrong seq) refuse.
func TestCooperativeCloseBroadcastsLatestSplitAndReplaysTheSameAnswer(t *testing.T) {
	f, scheduler, broadcaster, _ := scheduledFixture(t)
	payer := f.record.PayerIdentityKey
	_ = scheduler

	// Nothing to close before any update is accepted.
	_, err := f.service.CooperativeClose(f.ctx, CloseRequest{ChannelID: f.channelID, Seq: 0, CloseSig: f.closeSig(0)}, payer)
	if ErrorCode(err) != CodeNothingToClose {
		t.Fatalf("close without an update = %v, want nothing-to-close", err)
	}
	f.accept(1, 100)
	f.accept(2, 250)

	// R18: a seq that is not lastSeq is stale and names the recorded seq.
	_, err = f.service.CooperativeClose(f.ctx, CloseRequest{ChannelID: f.channelID, Seq: 1, CloseSig: f.closeSig(1)}, payer)
	var staleErr *StaleError
	if ErrorCode(err) != CodeStale || !errors.As(err, &staleErr) || staleErr.Seq != 2 {
		t.Fatalf("stale close = %v (seq %+v), want stale with seq 2", err, staleErr)
	}
	// R17: a signature over another seq, or a non-DER one, is bad-signature.
	_, err = f.service.CooperativeClose(f.ctx, CloseRequest{ChannelID: f.channelID, Seq: 2, CloseSig: f.closeSig(1)}, payer)
	if ErrorCode(err) != CodeBadSignature {
		t.Fatalf("mismatched closeSig = %v, want bad-signature", err)
	}
	withSighash := f.closeSig(2) + "41"
	_, err = f.service.CooperativeClose(f.ctx, CloseRequest{ChannelID: f.channelID, Seq: 2, CloseSig: withSighash}, payer)
	if ErrorCode(err) != CodeBadSignature {
		t.Fatalf("closeSig with a sighash byte = %v, want bad-signature", err)
	}
	// Anyone but the payer gets the unknown-channel answer.
	_, err = f.service.CooperativeClose(f.ctx, CloseRequest{ChannelID: f.channelID, Seq: 2, CloseSig: f.closeSig(2)}, hex.EncodeToString(fixedKey(9).PubKey().Compressed()))
	if ErrorCode(err) != CodeUnknownChannel {
		t.Fatalf("other caller = %v, want unknown-channel", err)
	}
	if record, _ := f.store.Get(f.channelID); record.State != StateActive || broadcaster.count() != 0 {
		t.Fatalf("refusals changed the channel: state %s, %d broadcasts", record.State, broadcaster.count())
	}

	record, err := f.service.CooperativeClose(f.ctx, CloseRequest{ChannelID: f.channelID, Seq: 2, CloseSig: f.closeSig(2)}, payer)
	if err != nil {
		t.Fatalf("cooperative close: %v", err)
	}
	if record.State != StateClosing || record.CloseTxID == "" || broadcaster.count() != 1 {
		t.Fatalf("after the close: state %s txid %q, %d broadcasts", record.State, record.CloseTxID, broadcaster.count())
	}
	if record.CloseBroadcastHeight != 100 {
		t.Fatalf("close broadcast height = %d, want the tip 100", record.CloseBroadcastHeight)
	}
	stored, _ := f.store.Get(f.channelID)
	if stored.LastAmount != 250 || stored.CloseTxID != record.CloseTxID {
		t.Fatalf("stored close = %+v", stored)
	}
	// The broadcast is the §4.4 split for the latest accepted amount: 250 to
	// N's script, V − F − 250 back to P's script, spending the deposit (CH2-C4).
	assertLatestSplit(t, broadcaster.raws[0], stored, 250)
	again, err := f.service.CooperativeClose(f.ctx, CloseRequest{ChannelID: f.channelID, Seq: 2, CloseSig: f.closeSig(2)}, payer)
	if err != nil || again.CloseTxID != record.CloseTxID || again.State != StateClosing || broadcaster.count() != 1 {
		t.Fatalf("replayed close = %+v, %v, %d broadcasts", again, err, broadcaster.count())
	}
	// An update after the close is refused as closed.
	if _, err := f.service.AcceptUpdate(f.ctx, Update{ChannelID: f.channelID, Sequence: 3, Amount: 300, Signature: f.signature(300)}); ErrorCode(err) != CodeClosed {
		t.Fatalf("update after the close = %v, want closed", err)
	}
}

// Without a scheduler the close is still recorded; the broadcast waits for one.
func TestCooperativeCloseWithoutSchedulerRecordsTheClose(t *testing.T) {
	f := activeChannelFixture(t)
	f.accept(1, 100)
	record, err := f.service.CooperativeClose(f.ctx, CloseRequest{ChannelID: f.channelID, Seq: 1, CloseSig: f.closeSig(1)}, f.record.PayerIdentityKey)
	if err != nil || record.State != StateClosing || record.CloseBroadcastHeight != 0 {
		t.Fatalf("close without a scheduler = %+v, %v", record, err)
	}
	for _, bad := range []CloseRequest{
		{ChannelID: f.channelID, Seq: 1, CloseSig: strings.ToUpper(f.closeSig(1))},
		{ChannelID: f.channelID, Seq: 1, CloseSig: "zz"},
		{ChannelID: f.channelID, Seq: 1},
		{ChannelID: "41", Seq: 1, CloseSig: f.closeSig(1)},
	} {
		if _, err := f.service.CooperativeClose(f.ctx, bad, f.record.PayerIdentityKey); ErrorCode(err) != CodeMalformed {
			t.Fatalf("close %+v = %v, want malformed", bad, err)
		}
	}
}
