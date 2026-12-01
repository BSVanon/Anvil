package config

import (
	"os"
	"strings"
	"testing"

	anvilrelease "github.com/BSVanon/Anvil/internal/release"
	"github.com/bsv-blockchain/go-sdk/script"
)

func TestInstallerHoldsNoMeshSeedLiteral(t *testing.T) {
	data, err := os.ReadFile("../../scripts/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "wss://") {
		t.Fatal("install.sh must not hold a mesh seed; guided Go uses DefaultMeshSeed")
	}
}

func TestDefaultReleaseDiscoveryAddressFollowsCompiledReleaseKey(t *testing.T) {
	keys, err := anvilrelease.TrustedKeys()
	if err != nil || len(keys) == 0 {
		t.Fatalf("compiled release keys: count=%d err=%v", len(keys), err)
	}
	address, err := script.NewAddressFromPublicKey(keys[0], true)
	if err != nil {
		t.Fatal(err)
	}
	if address.AddressString != DefaultReleaseDiscoveryAddress {
		t.Fatalf("discovery address %q does not match first compiled release key (%q)", DefaultReleaseDiscoveryAddress, address.AddressString)
	}
}
