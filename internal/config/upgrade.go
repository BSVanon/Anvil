package config

import (
	"errors"

	"github.com/BSVanon/Anvil/internal/addrcheck"
	"github.com/BSVanon/Anvil/internal/chainnet"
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
	return finalizeUpgradeFor(c, chainnet.Mainnet)
}

// finalizeUpgradeFor validates [upgrade] for network n. The discovery
// address must be a P2PKH address of n. On testnet, which has no release
// discovery address, it may be empty: chain discovery is then off.
func finalizeUpgradeFor(c *UpgradeConfig, n chainnet.Network) error {
	switch c.Discovery {
	case UpgradeDiscoveryHostedThenChain, UpgradeDiscoveryHosted, UpgradeDiscoveryChain:
	default:
		return errors.New("upgrade.discovery must be hosted_then_chain, hosted or chain")
	}
	if n == chainnet.Testnet {
		if c.DiscoveryAddress == "" {
			if c.Discovery == UpgradeDiscoveryChain {
				return errors.New("upgrade.discovery = chain needs upgrade.discovery_address on testnet")
			}
			return nil
		}
		if _, err := addrcheck.ParseP2PKHAddressFor(c.DiscoveryAddress, chainnet.For(n).AddressVersion); err != nil {
			return errors.New("upgrade.discovery_address must be a testnet P2PKH address")
		}
		return nil
	}
	address, err := addrcheck.ParseP2PKHAddress(c.DiscoveryAddress)
	if err != nil {
		return errors.New("upgrade.discovery_address must be a mainnet P2PKH address")
	}
	canonical, err := script.NewAddressFromPublicKeyHash(address.PublicKeyHash, chainnet.For(n).MainnetAddresses())
	if err != nil || canonical.AddressString != c.DiscoveryAddress {
		return errors.New("upgrade.discovery_address must be a mainnet P2PKH address")
	}
	return nil
}
