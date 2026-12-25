package wallet

import (
	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/defs"
)

// walletNetwork is the wallet toolbox's network constant for the network this
// process runs on: defs.NetworkMainnet ("main") or defs.NetworkTestnet
// ("test").
func walletNetwork() defs.BSVNetwork { return defs.BSVNetwork(chainnet.Active().WalletNetwork) }
