package channels

import (
	"errors"
	"testing"

	internals "github.com/BSVanon/Anvil/internal/spv"
)

func TestReorgDeactivationFailureReturnsUnavailable(t *testing.T) {
	for name, inject := range map[string]func(*Store){
		"write": func(store *Store) {
			store.writeFailure = func() error { return errors.New("injected write failure") }
		},
		"directory sync": func(store *Store) {
			store.syncFailure = func() error { return errors.New("injected sync failure") }
		},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := activeChannelFixture(t)
			fixture.proofs.status = &internals.TxStatusResult{Found: false}
			inject(fixture.store)
			_, err := fixture.service.StatusFor(fixture.ctx, fixture.channelID, fixture.record.PayerIdentityKey)
			if ErrorCode(err) != CodeUnavailable {
				t.Fatalf("status after failed deactivation = %v", err)
			}
			record, _ := fixture.store.Get(fixture.channelID)
			if record.State != StateActive {
				t.Fatalf("in-memory state advanced to %s", record.State)
			}
		})
	}
}
