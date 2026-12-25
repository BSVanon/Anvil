package chainnet

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// The scan's address rules (scan_address_rules_test.go) on a sample file:
// every network flag that is not the table's MainnetAddresses() is refused,
// whatever expression wraps it, directly or through a variable bound to a
// constructor; go-sdk helpers that pick mainnet themselves are refused; the
// table's flag passes.
func TestScanRefusesALiteralAddressNetworkFlag(t *testing.T) {
	source := `package sample

import (
	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/bsv-blockchain/go-sdk/compat/bip32"
	sdk "github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
)

const mainnet = true

var derive = sdk.NewAddressFromPublicKey

func sample(pub any, hash []byte, s *sdk.Script, x bool, key *bip32.ExtendedKey) {
	sdk.NewAddressFromPublicKey(nil, true)
	sdk.NewAddressFromPublicKeyHash(hash, false)
	sdk.NewAddressFromPublicKeyString("", true)
	sdk.NewAddressFromPublicKeyWithCompression(nil, true, true)
	derive(nil, true)
	local := sdk.NewAddressFromPublicKeyHash
	local(hash, false)
	sdk.NewAddressFromPublicKey(nil, x || true)
	sdk.NewAddressFromPublicKey(nil, (true))
	sdk.NewAddressFromPublicKey(nil, !false)
	sdk.NewAddressFromPublicKey(nil, mainnet)
	sdk.NewAddressFromPublicKey(nil, x)
	sdk.NewAddressFromPublicKey(nil, (chainnet.Active().MainnetAddresses()))
	p2pkh.Decode(s, true)
	s.Address()
	s.Addresses()
	bip32.GetAddressFromHDKey(key)
	bip32.GetAddressStringFromHDKey(key)
	bip32.GetAddressesForPath(key, 1)

	sdk.NewAddressFromPublicKey(nil, chainnet.Active().MainnetAddresses())
	sdk.NewAddressFromPublicKeyHash(hash, chainnet.For(chainnet.Testnet).MainnetAddresses())
	derive(nil, chainnet.Active().MainnetAddresses())
	p2pkh.Decode(s, chainnet.Active().MainnetAddresses())
}
`
	path := filepath.Join(t.TempDir(), "sample.go")
	if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	hits := scanNetworkValues(t, path)
	sort.Strings(hits)
	want := []string{
		"address network flag not from the table at derive (sdk.NewAddressFromPublicKey)",
		"address network flag not from the table at local (sdk.NewAddressFromPublicKeyHash)",
		"address network flag not from the table at p2pkh.Decode",
		"address network flag not from the table at sdk.NewAddressFromPublicKey",
		"address network flag not from the table at sdk.NewAddressFromPublicKey",
		"address network flag not from the table at sdk.NewAddressFromPublicKey",
		"address network flag not from the table at sdk.NewAddressFromPublicKey",
		"address network flag not from the table at sdk.NewAddressFromPublicKey",
		"address network flag not from the table at sdk.NewAddressFromPublicKey",
		"address network flag not from the table at sdk.NewAddressFromPublicKey",
		"address network flag not from the table at sdk.NewAddressFromPublicKeyHash",
		"address network flag not from the table at sdk.NewAddressFromPublicKeyString",
		"address network flag not from the table at sdk.NewAddressFromPublicKeyWithCompression",
		"mainnet-only address function bip32.GetAddressFromHDKey",
		"mainnet-only address function bip32.GetAddressStringFromHDKey",
		"mainnet-only address function bip32.GetAddressesForPath",
		"mainnet-only address method .Address()",
		"mainnet-only address method .Addresses()",
	}
	if strings.Join(hits, "\n") != strings.Join(want, "\n") {
		t.Fatalf("hits:\n%s\nwant:\n%s", strings.Join(hits, "\n"), strings.Join(want, "\n"))
	}
}

// The flag the table gives each network: go-sdk builds the mainnet version
// byte for true and the testnet one for false.
func TestMainnetAddressesFollowsTheTable(t *testing.T) {
	if !For(Mainnet).MainnetAddresses() {
		t.Fatal("mainnet addresses must take the mainnet form")
	}
	if For(Testnet).MainnetAddresses() {
		t.Fatal("testnet addresses must take the testnet form")
	}
}
