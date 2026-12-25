package wallet

import (
	"testing"

	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/bsv-blockchain/go-sdk/script/interpreter/scriptflag"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/defs"
)

// TestWalletFollowsTheNetwork: the toolbox network constant and the script
// activation heights the wallet's chain tracker reports are the node's
// network's.
func TestWalletFollowsTheNetwork(t *testing.T) {
	if walletNetwork() != defs.NetworkMainnet {
		t.Fatalf("mainnet wallet network %q", walletNetwork())
	}
	if (&AnvilServices{}).ActivationHeights() != scriptflag.MainNetActivationHeights {
		t.Fatal("mainnet activation heights changed")
	}
	t.Cleanup(func() { chainnet.SetActive(chainnet.Mainnet) })
	chainnet.SetActive(chainnet.Testnet)
	if walletNetwork() != defs.NetworkTestnet {
		t.Fatalf("testnet wallet network %q", walletNetwork())
	}
	if (&AnvilServices{}).ActivationHeights() != scriptflag.TestNetActivationHeights {
		t.Fatal("testnet activation heights are not testnet's")
	}
}
