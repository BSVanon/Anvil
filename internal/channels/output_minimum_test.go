package channels

import (
	"strings"
	"testing"

	internals "github.com/BSVanon/Anvil/internal/spv"
)

func TestConfiguredMinimumMakesOpenedChannelUsable(t *testing.T) {
	config := Config{
		Enabled: true, CloseMarginBlocks: 10, DefaultLockBlocks: 50, MaxLockBlocks: 100,
		MinFeeSatoshis: 100, MinOutputSatoshis: 1000,
	}
	fixture := newChannelFixtureWithConfig(t, 1, config)
	if got, want := fixture.service.Terms().MinDeposit, uint64(1100); got != want {
		t.Fatalf("minDeposit = %d, want %d", got, want)
	}
	tooSmall := OpenRequest{
		ChannelID: strings.Repeat("32", 32), PayerIdentityKey: fixture.record.PayerIdentityKey,
		DepositTxID: fixture.record.DepositTxID, DepositValue: 1099,
		RefundLockTime: fixture.record.RefundLockTime, Fee: config.MinFeeSatoshis,
	}
	if _, err := fixture.service.Open(fixture.ctx, tooSmall); ErrorCode(err) != CodeTermsViolation {
		t.Fatalf("open below usable minimum = %v", err)
	}

	fixture.fund()
	fixture.proofs.status = &internals.TxStatusResult{Found: true, Mined: true, BlockHeight: 90}
	if _, err := fixture.service.Credit(fixture.ctx, fixture.channelID); err != nil {
		t.Fatal(err)
	}
	const amount = uint64(1000)
	accepted, err := fixture.service.AcceptUpdate(fixture.ctx, Update{
		ChannelID: fixture.channelID, Sequence: 1, Amount: amount, Signature: fixture.signature(amount),
	})
	if err != nil || accepted.LastAmount != amount {
		t.Fatalf("usable configured channel update = %+v, %v", accepted, err)
	}
}

func TestUpdatesRefuseOutputsBelowConfiguredMinimum(t *testing.T) {
	for name, amount := range map[string]uint64{
		"node output":  99,
		"payer change": 9801,
	} {
		t.Run(name, func(t *testing.T) {
			fixture := activeChannelFixture(t)
			fixture.service.config.MinOutputSatoshis = 100
			update := Update{ChannelID: fixture.channelID, Sequence: 1, Amount: amount, Signature: "not-hex"}
			if _, err := fixture.service.AcceptUpdate(fixture.ctx, update); ErrorCode(err) != CodeTermsViolation {
				t.Fatalf("below-minimum output = %v", err)
			}
			record, _ := fixture.store.Get(fixture.channelID)
			if record.LastSequence != 0 || record.LastAmount != 0 {
				t.Fatalf("below-minimum update persisted: %+v", record)
			}
		})
	}
}

func TestUpdateAllowsZeroPayerChange(t *testing.T) {
	fixture := activeChannelFixture(t)
	fixture.service.config.MinOutputSatoshis = 100
	amount := fixture.record.DepositValue - fixture.record.Fee
	update := Update{ChannelID: fixture.channelID, Sequence: 1, Amount: amount, Signature: fixture.signature(amount)}
	accepted, err := fixture.service.AcceptUpdate(fixture.ctx, update)
	if err != nil || accepted.LastAmount != amount {
		t.Fatalf("full spend = %+v, %v", accepted, err)
	}
}
