//go:build nobdk

package wallet

import (
	"testing"

	toolboxstorage "github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage"
)

func TestNoBDKBuildUsesBuiltinSignatureBackend(t *testing.T) {
	if got := toolboxstorage.SignatureBackend(); got != "go-sdk-builtin" {
		t.Fatalf("signature backend = %q, want go-sdk-builtin", got)
	}
}
