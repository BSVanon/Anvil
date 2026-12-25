package headers

import (
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/BSVanon/Anvil/internal/p2p"
)

// TestTestnetSmokeHeaderSync is opt-in, like the regtest arms: it makes live
// P2P connections to public testnet. Set ANVIL_TESTNET_SMOKE=1 to run it, and
// ANVIL_TESTNET_SMOKE_PEER=host:port to use a peer other than the testnet
// table's seed. A fresh testnet store syncs from genesis through the real
// header rules until it holds at least 2,000 headers or two minutes pass.
func TestTestnetSmokeHeaderSync(t *testing.T) {
	if os.Getenv("ANVIL_TESTNET_SMOKE") != "1" {
		t.Skip("opt-in: set ANVIL_TESTNET_SMOKE=1 to sync headers from public testnet")
	}
	p := chainnet.For(chainnet.Testnet)
	peer := os.Getenv("ANVIL_TESTNET_SMOKE_PEER")
	if peer == "" {
		peer = p.P2PSeeds[0]
	}
	s, err := NewStoreForNetwork(t.TempDir(), chainnet.Testnet)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	syncer := NewSyncerWithOptions(s, p.WireNet, slog.Default(), p2p.Options{DialTimeout: 15 * time.Second, ReadTimeout: 60 * time.Second}, 0)
	done := make(chan error, 1)
	go func() { _, err := syncer.SyncFrom(peer); done <- err }()
	deadline := time.After(2 * time.Minute)
	for s.Tip() < 2000 {
		select {
		case err := <-done:
			if s.Tip() < 2000 {
				t.Fatalf("sync from %s stopped at %d: %v", peer, s.Tip(), err)
			}
		case <-deadline:
			t.Fatalf("sync from %s reached only %d in two minutes", peer, s.Tip())
		case <-time.After(time.Second):
		}
	}
	t.Logf("testnet header sync from %s reached height %d", peer, s.Tip())
}
