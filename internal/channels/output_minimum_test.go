package channels

import "testing"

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
