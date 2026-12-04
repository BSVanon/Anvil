package channels

import (
	"bytes"
	"encoding/hex"
	"errors"
	"path/filepath"
	"testing"

	internals "github.com/BSVanon/Anvil/internal/spv"
)

// A reissue whose record was renamed into place but whose directory sync
// failed answers 503. After a restart the channel is active on the twin, and
// the payer must still be able to collect the refund signature that spends it.
func TestCommittedReissueReturnsStoredRefundAfterAmbiguousCommitAndRestart(t *testing.T) {
	fixture := newChannelFixture(t, 1)
	fixture.fund()
	payer := fixture.record.PayerIdentityKey
	twin, twinBEEF := resignedDeposit(t, fixture, nil)
	failOnce := true
	fixture.store.syncFailure = func() error {
		if failOnce {
			failOnce = false
			return errors.New("injected directory sync failure after rename")
		}
		return nil
	}
	if _, err := fixture.service.Reissue(fixture.ctx, fixture.channelID, payer, twinBEEF, 0); ErrorCode(err) != CodeUnavailable {
		t.Fatalf("ambiguous reissue commit = %v", err)
	}
	if _, err := fixture.service.Reissue(fixture.ctx, fixture.channelID, payer, twinBEEF, 0); ErrorCode(err) != CodeUnavailable {
		t.Fatalf("retry before restart = %v", err)
	}

	reopened, err := OpenStore(filepath.Dir(fixture.store.dir))
	if err != nil {
		t.Fatal(err)
	}
	durable, _ := reopened.Get(fixture.channelID)
	if durable.State != StateActive || durable.DepositTxID != twin.TxID().String() {
		t.Fatalf("the injected failure did not follow the rename: %+v", durable)
	}
	restarted, err := NewService(fixture.ctx, fixture.service.config, reopened, fixture.nodeWallet, fixture.chain, fixture.proofs)
	if err != nil {
		t.Fatal(err)
	}
	response, err := restarted.Reissue(fixture.ctx, fixture.channelID, payer, twinBEEF, 0)
	if err != nil {
		t.Fatalf("identical retry after restart = %v", err)
	}
	if response.ChannelID != fixture.channelID || response.RefundSig != durable.RefundSignature {
		t.Fatalf("retry answered %+v, want the stored refund signature", response)
	}
	refund, err := refundFor(durable)
	if err != nil {
		t.Fatal(err)
	}
	if refund.Inputs[0].SourceTXID.String() != twin.TxID().String() {
		t.Fatal("stored refund does not spend the twin")
	}
	digest, _ := SignatureHashFor(refund)
	signature, _ := hex.DecodeString(response.RefundSig)
	nodeKey, _ := parsePublicKey(durable.NodeKey)
	if err := verifyTransactionSignature(signature, digest, nodeKey); err != nil {
		t.Fatalf("returned refund signature does not spend the confirmed twin: %v", err)
	}
	unchanged, _ := reopened.Get(fixture.channelID)
	if unchanged.State != StateActive || unchanged.DepositTxID != durable.DepositTxID || unchanged.RefundSignature != durable.RefundSignature ||
		!bytes.Equal(unchanged.DepositBEEF, durable.DepositBEEF) || !bytes.Equal(unchanged.ConfirmationBEEF, durable.ConfirmationBEEF) {
		t.Fatalf("idempotent retry changed the record: %+v", unchanged)
	}

	if _, err := restarted.Reissue(fixture.ctx, fixture.channelID, fixedKey(70).PubKey().ToDERHex(), twinBEEF, 0); ErrorCode(err) != CodeUnknownChannel {
		t.Fatalf("another payer's retry = %v", err)
	}
	if _, err := restarted.Reissue(fixture.ctx, fixture.channelID, payer, twinBEEF, 1); ErrorCode(err) != CodeReissueRefused {
		t.Fatalf("same twin with another output = %v", err)
	}
	other, _ := resignedDeposit(t, fixture, nil)
	// resignedDeposit moved the height-91 root to the second twin. Give each
	// twin its own block so both stay confirmed on the node's header chain.
	fixture.chain.roots[91] = *twin.TxID()
	setProof(other, 92)
	fixture.chain.roots[92] = *other.TxID()
	otherBEEF, err := other.AtomicBEEF(false)
	if err != nil {
		t.Fatal(err)
	}
	if other.TxID().String() == twin.TxID().String() {
		t.Fatal("second twin has the first twin's txid")
	}
	if _, err := restarted.Reissue(fixture.ctx, fixture.channelID, payer, otherBEEF, 0); ErrorCode(err) != CodeReissueRefused {
		t.Fatalf("different confirmed twin after committed reissue = %v", err)
	}
	if current, _ := reopened.Get(fixture.channelID); current.DepositTxID != twin.TxID().String() || current.RefundSignature != durable.RefundSignature {
		t.Fatalf("different twin changed the committed reissue: %+v", current)
	}

	fixture.store, fixture.service = reopened, restarted
	fixture.proofs.status = &internals.TxStatusResult{Found: true, Mined: true, BlockHeight: 91}
	fixture.proofs.beef = twinBEEF
	update := Update{ChannelID: fixture.channelID, Sequence: 1, Amount: 100, Signature: fixture.signature(100)}
	if _, err := restarted.AcceptUpdate(fixture.ctx, update); err != nil {
		t.Fatalf("update on the reissued channel = %v", err)
	}
	if _, err := restarted.Reissue(fixture.ctx, fixture.channelID, payer, twinBEEF, 0); ErrorCode(err) != CodeReissueRefused {
		t.Fatalf("retry after an accepted update = %v", err)
	}
}
