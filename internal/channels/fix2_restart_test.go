package channels

import (
	"path/filepath"
	"strings"
	"testing"
)

// K4: a closed record whose node output is not yet inserted still needs the
// node key, so a restart under a different wallet refuses to start.
func TestRestartWithDifferentWalletRefusesClosedChannelOwingEarnings(t *testing.T) {
	f, _, _ := closedWithEarnings(t, &fakeEarnings{})
	if _, err := f.store.Update(f.channelID, func(r *Record) error { r.EarningsInserted = false; return nil }); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenStore(filepath.Dir(f.store.dir))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewService(f.ctx, f.service.config, reopened, f.nodeWallet, f.chain, f.proofs); err != nil {
		t.Fatalf("same wallet restart: %v", err)
	}
	_, err = NewService(f.ctx, f.service.config, reopened, protoWallet(t, fixedKey(51)), f.chain, f.proofs)
	if err == nil || !strings.Contains(err.Error(), "do not match the current wallet") {
		t.Fatalf("different wallet with an owed close = %v, want a refusal", err)
	}
}

// K4: once the output is inserted (or refused), the record no longer binds.
func TestRestartWithDifferentWalletAllowsSettledClosedChannel(t *testing.T) {
	f, _, _ := closedWithEarnings(t, &fakeEarnings{})
	reopened, err := OpenStore(filepath.Dir(f.store.dir))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewService(f.ctx, f.service.config, reopened, protoWallet(t, fixedKey(51)), f.chain, f.proofs); err != nil {
		t.Fatalf("settled closed record blocked a restart: %v", err)
	}
}
