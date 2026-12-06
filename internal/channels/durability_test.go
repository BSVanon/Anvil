package channels

import (
	"errors"
	"path/filepath"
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
			fixture.proofs.status = &internals.TxStatusResult{Found: true, Mined: false} // a positive unmined answer, not a miss (CH2-P2)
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

func TestDirectorySyncFailureCannotRollBackHigherUpdate(t *testing.T) {
	fixture := activeChannelFixture(t)
	fail := true
	fixture.service.beforeUpdateCommit = func() {
		fixture.service.beforeUpdateCommit = nil
		fixture.store.syncFailure = func() error {
			if fail {
				fail = false
				return errors.New("injected sync failure")
			}
			return nil
		}
	}
	higher := Update{ChannelID: fixture.channelID, Sequence: 2, Amount: 200, Signature: fixture.signature(200)}
	if _, err := fixture.service.AcceptUpdate(fixture.ctx, higher); ErrorCode(err) != CodeUnavailable {
		t.Fatalf("ambiguous higher update = %v", err)
	}
	staleMemory, _ := fixture.store.Get(fixture.channelID)
	if staleMemory.LastSequence != 0 || staleMemory.LastAmount != 0 {
		t.Fatalf("memory advanced before full durability: %+v", staleMemory)
	}

	reopened, err := OpenStore(filepath.Dir(fixture.store.dir))
	if err != nil {
		t.Fatal(err)
	}
	durable, _ := reopened.Get(fixture.channelID)
	if durable.LastSequence != 2 || durable.LastAmount != 200 {
		t.Fatalf("renamed durable record = %+v", durable)
	}
	lower := Update{ChannelID: fixture.channelID, Sequence: 1, Amount: 100, Signature: fixture.signature(100)}
	if _, err := fixture.service.AcceptUpdate(fixture.ctx, lower); ErrorCode(err) != CodeUnavailable {
		t.Fatalf("lower update after ambiguous commit = %v", err)
	}
	if status, err := fixture.service.StatusFor(fixture.ctx, fixture.channelID, fixture.record.PayerIdentityKey); ErrorCode(err) != CodeUnavailable || status != nil {
		t.Fatalf("status after ambiguous commit = %+v, %v", status, err)
	}

	restarted, err := NewService(fixture.ctx, fixture.service.config, reopened, fixture.nodeWallet, fixture.chain, fixture.proofs)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.AcceptUpdate(fixture.ctx, lower); ErrorCode(err) != CodeStale {
		t.Fatalf("lower update after restart = %v", err)
	}
}

func injectChannelCommitFailure(store *Store, kind string) {
	if kind == "write" {
		store.writeFailure = func() error { return errors.New("injected private write detail") }
		return
	}
	store.syncFailure = func() error { return errors.New("injected private sync detail") }
}

func TestEveryMoneyStateCommitFailureIsUnavailable(t *testing.T) {
	for _, kind := range []string{"write", "directory sync"} {
		for _, operation := range []string{"open", "fund", "activation", "reissue", "update"} {
			t.Run(kind+"/"+operation, func(t *testing.T) {
				fixture := newChannelFixture(t, 1)
				var err error
				switch operation {
				case "open":
					injectChannelCommitFailure(fixture.store, kind)
					_, err = fixture.service.Open(fixture.ctx, nextOpen(fixture.record, "62", 150))
				case "fund":
					injectChannelCommitFailure(fixture.store, kind)
					_, err = fixture.service.Fund(fixture.ctx, fixture.channelID, fixture.record.PayerIdentityKey, fixture.fundBEEF)
				case "activation":
					fixture.fund()
					fixture.proofs.status = &internals.TxStatusResult{Found: true, Mined: true, BlockHeight: 90}
					injectChannelCommitFailure(fixture.store, kind)
					_, err = fixture.service.StatusFor(fixture.ctx, fixture.channelID, fixture.record.PayerIdentityKey)
				case "reissue":
					fixture.fund()
					_, twinBEEF := resignedDeposit(t, fixture, nil)
					injectChannelCommitFailure(fixture.store, kind)
					_, err = fixture.service.Reissue(fixture.ctx, fixture.channelID, fixture.record.PayerIdentityKey, twinBEEF, 0)
				case "update":
					fixture = activeChannelFixture(t)
					fixture.service.beforeUpdateCommit = func() {
						fixture.service.beforeUpdateCommit = nil
						injectChannelCommitFailure(fixture.store, kind)
					}
					_, err = fixture.service.AcceptUpdate(fixture.ctx, Update{
						ChannelID: fixture.channelID, Sequence: 1, Amount: 100, Signature: fixture.signature(100),
					})
				}
				if ErrorCode(err) != CodeUnavailable {
					t.Fatalf("%s commit failure = %v", operation, err)
				}
			})
		}
	}
}
