package channels

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	internals "github.com/BSVanon/Anvil/internal/spv"
	"github.com/bsv-blockchain/go-sdk/chainhash"
)

func activeChannelFixture(t *testing.T) *channelFixture {
	t.Helper()
	fixture := newChannelFixture(t, 1)
	fixture.fund()
	fixture.proofs.status = &internals.TxStatusResult{Found: true, Mined: true, BlockHeight: 90}
	if _, err := fixture.service.Credit(fixture.ctx, fixture.channelID); err != nil {
		t.Fatal(err)
	}
	return fixture
}

func TestCorruptDepositAndConfirmationBEEFFailClosedOnReload(t *testing.T) {
	for _, field := range []string{"depositBeef", "confirmationBeef"} {
		t.Run(field, func(t *testing.T) {
			fixture := activeChannelFixture(t)
			path := filepath.Join(fixture.store.dir, fixture.channelID+".json")
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var record Record
			if err := json.Unmarshal(raw, &record); err != nil {
				t.Fatal(err)
			}
			if field == "depositBeef" {
				record.DepositBEEF[0] ^= 0xff
			} else {
				record.ConfirmationBEEF[0] ^= 0xff
			}
			raw, _ = json.Marshal(&record)
			if err := os.WriteFile(path, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := OpenStore(filepath.Dir(fixture.store.dir)); err == nil || !strings.Contains(err.Error(), "corrupt channel record") {
				t.Fatalf("corrupt %s reload = %v", field, err)
			}
		})
	}
}

type rejectingRootChain struct{ height uint32 }

func (c rejectingRootChain) IsValidRootForHeight(context.Context, *chainhash.Hash, uint32) (bool, error) {
	return false, nil
}
func (c rejectingRootChain) CurrentHeight(context.Context) (uint32, error) { return c.height, nil }

func TestActiveProofIsRecheckedAgainstHeadersAtStartup(t *testing.T) {
	fixture := activeChannelFixture(t)
	reopened, err := OpenStore(filepath.Dir(fixture.store.dir))
	if err != nil {
		t.Fatal(err)
	}
	// CH2-P5: the mismatch marks the channel for recheck instead of refusing to boot.
	service, err := NewService(fixture.ctx, fixture.service.config, reopened, fixture.nodeWallet, rejectingRootChain{height: 100}, fixture.proofs)
	if err != nil {
		t.Fatalf("wrong-root startup = %v", err)
	}
	record, _ := reopened.Get(fixture.channelID)
	if record.State != StateAwaitingConfirmation || len(record.ConfirmationBEEF) == 0 || service.RecheckPending() != 1 {
		t.Fatalf("wrong-root startup left state=%s proof=%d pending=%d", record.State, len(record.ConfirmationBEEF), service.RecheckPending())
	}
}
