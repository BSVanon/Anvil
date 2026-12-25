package addrcheck

import (
	"errors"
	"testing"

	"github.com/BSVanon/Anvil/internal/chainnet"
)

const (
	mainnetAddress = "19NDXHQTLft4rvwqEQ3jv4Bi8NVrXGxct"
	testnetAddress = "mipcBbFg9gMiCh81Kj8tqqdgoZub1ZJRfn"
)

func TestAddressesFollowTheNetwork(t *testing.T) {
	if _, err := ParseNetworkP2PKHAddress(mainnetAddress, chainnet.Mainnet); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseNetworkP2PKHAddress(testnetAddress, chainnet.Testnet); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseNetworkP2PKHAddress(mainnetAddress, chainnet.Testnet); !errors.Is(err, ErrNotTestnet) {
		t.Fatalf("mainnet address on testnet: %v", err)
	}
	if _, err := ParseMainnetP2PKHAddress(testnetAddress); !errors.Is(err, ErrNotMainnet) {
		t.Fatalf("testnet address on mainnet: %v", err)
	}
	if _, err := ParseActiveP2PKHAddress(testnetAddress); !errors.Is(err, ErrNotMainnet) {
		t.Fatalf("active mainnet took a testnet address: %v", err)
	}
	t.Cleanup(func() { chainnet.SetActive(chainnet.Mainnet) })
	chainnet.SetActive(chainnet.Testnet)
	if _, err := ParseActiveP2PKHAddress(testnetAddress); err != nil {
		t.Fatalf("active testnet refused a testnet address: %v", err)
	}
	if _, err := ParseActiveP2PKHAddress(mainnetAddress); !errors.Is(err, ErrNotTestnet) {
		t.Fatalf("active testnet took a mainnet address: %v", err)
	}
}
