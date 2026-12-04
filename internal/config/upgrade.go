package config

import (
	"errors"

	"github.com/BSVanon/Anvil/internal/addrcheck"
	"github.com/bsv-blockchain/go-sdk/script"
)

const (
	UpgradeDiscoveryHostedThenChain = "hosted_then_chain"
	UpgradeDiscoveryHosted          = "hosted"
	UpgradeDiscoveryChain           = "chain"
)

// UpgradeConfig chooses only how a signed release is discovered. Neither
// field changes the compiled release keys used to authenticate it.
type UpgradeConfig struct {
	Discovery        string `toml:"discovery"`
	DiscoveryAddress string `toml:"discovery_address"`
}

func finalizeUpgrade(c *UpgradeConfig) error {
	switch c.Discovery {
	case UpgradeDiscoveryHostedThenChain, UpgradeDiscoveryHosted, UpgradeDiscoveryChain:
	default:
		return errors.New("upgrade.discovery must be hosted_then_chain, hosted or chain")
	}
	address, err := addrcheck.ParseP2PKHAddress(c.DiscoveryAddress)
	if err != nil {
		return errors.New("upgrade.discovery_address must be a mainnet P2PKH address")
	}
	canonical, err := script.NewAddressFromPublicKeyHash(address.PublicKeyHash, true)
	if err != nil || canonical.AddressString != c.DiscoveryAddress {
		return errors.New("upgrade.discovery_address must be a mainnet P2PKH address")
	}
	return nil
}
