package releasechain

import (
	"strings"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// mistypedGenesisAddress is the genesis coinbase address with its second
// character changed, so its Base58Check checksum does not match.
const mistypedGenesisAddress = "1B1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa"

func TestBuildReleaseRejectsChecksumInvalidChangeAddress(t *testing.T) {
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	_, err = BuildRelease(transaction.NewTransaction(), key, mistypedGenesisAddress, testDiscoveryAddress, 1, Manifest{}, nil, 1)
	if err == nil || !strings.Contains(err.Error(), "address checksum does not match") {
		t.Fatalf("error=%v, want checksum rejection", err)
	}
}
