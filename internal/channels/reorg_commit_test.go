package channels

import (
	"testing"

	internals "github.com/BSVanon/Anvil/internal/spv"
)

func TestCreditRechecksProofAtCommitAfterReorg(t *testing.T) {
	fixture := newChannelFixture(t, 1)
	fixture.fund()
	fixture.proofs.status = &internals.TxStatusResult{Found: true, Mined: true, BlockHeight: 90}
	fixture.service.beforeCreditCommit = func() { fixture.chain.reject = true }
	if _, err := fixture.service.Credit(fixture.ctx, fixture.channelID); ErrorCode(err) != CodeNotCredited {
		t.Fatalf("credit across reorg = %v", err)
	}
	record, _ := fixture.store.Get(fixture.channelID)
	if record.State != StateAwaitingConfirmation || len(record.ConfirmationBEEF) != 0 {
		t.Fatalf("credited across reorg: state=%s proof=%d", record.State, len(record.ConfirmationBEEF))
	}
}

func TestUpdateRechecksProofAtCommitAfterReorg(t *testing.T) {
	fixture := activeChannelFixture(t)
	fixture.service.beforeUpdateCommit = func() { fixture.chain.reject = true }
	update := Update{ChannelID: fixture.channelID, Sequence: 1, Amount: 100, Signature: fixture.signature(100)}
	if _, err := fixture.service.AcceptUpdate(fixture.ctx, update); ErrorCode(err) != CodeNotCredited {
		t.Fatalf("update across reorg = %v", err)
	}
	record, _ := fixture.store.Get(fixture.channelID)
	if record.State != StateAwaitingConfirmation || record.LastSequence != 0 || record.LastAmount != 0 {
		t.Fatalf("update credited across reorg: state=%s seq=%d amount=%d", record.State, record.LastSequence, record.LastAmount)
	}
}

func TestReissueRechecksProofAtCommitAfterReorg(t *testing.T) {
	fixture := newChannelFixture(t, 1)
	fixture.fund()
	twin, twinBEEF := resignedDeposit(t, fixture, nil)
	fixture.service.beforeReissueCommit = func() { fixture.chain.reject = true }
	if _, err := fixture.service.Reissue(fixture.ctx, fixture.channelID, fixture.record.PayerIdentityKey, twinBEEF, 0); ErrorCode(err) != CodeReissueRefused {
		t.Fatalf("reissue across reorg = %v", err)
	}
	record, _ := fixture.store.Get(fixture.channelID)
	if record.State != StateAwaitingConfirmation || record.DepositTxID == twin.TxID().String() || len(record.ConfirmationBEEF) != 0 {
		t.Fatalf("reissue credited across reorg: %+v", record)
	}
}
