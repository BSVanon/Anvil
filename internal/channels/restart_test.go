package channels

import (
	"path/filepath"
	"strings"
	"testing"

	internals "github.com/BSVanon/Anvil/internal/spv"
)

func TestRestartWithDifferentWalletRefusesActiveChannels(t *testing.T) {
	fixture := newChannelFixture(t, 1)
	fixture.fund()
	fixture.proofs.status = &internals.TxStatusResult{Found: true, Mined: true, BlockHeight: 90}
	if _, err := fixture.service.Credit(fixture.ctx, fixture.channelID); err != nil {
		t.Fatal(err)
	}

	reopened, err := OpenStore(filepath.Dir(fixture.store.dir))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewService(fixture.ctx, fixture.service.config, reopened, fixture.nodeWallet, fixture.chain, fixture.proofs); err != nil {
		t.Fatalf("same wallet restart: %v", err)
	}
	differentWallet := protoWallet(t, fixedKey(51))
	_, err = NewService(fixture.ctx, fixture.service.config, reopened, differentWallet, fixture.chain, fixture.proofs)
	if err == nil || !strings.Contains(err.Error(), "1 non-terminal channel") {
		t.Fatalf("different wallet restart = %v", err)
	}
	for _, secret := range []string{fixture.record.NodeKey, fixture.record.PayerKey} {
		if strings.Contains(err.Error(), secret) {
			t.Fatal("startup error exposed a channel key")
		}
	}
}
