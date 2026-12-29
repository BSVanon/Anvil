package beefnorm

import (
	"errors"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func TestNormalizeProofPanicNamesOnlyItsType(t *testing.T) {
	raw, _, _, _, _ := ts210(t)
	original := canonicalizeProofs
	t.Cleanup(func() { canonicalizeProofs = original })
	canonicalizeProofs = func(*transaction.Beef, map[chainhash.Hash]*transaction.BeefTx, map[int][]*chainhash.Hash) ([]*transaction.MerklePath, bool, error) {
		panic("proof-normalization-marker")
	}
	got, err := Parse(raw)
	if got != nil || !errors.Is(err, ErrRefused) || !strings.HasSuffix(err.Error(), "normalizing its proofs panicked: string") ||
		strings.Contains(err.Error(), "proof-normalization-marker") {
		t.Fatalf("normalized BEEF = %v, error = %v", got, err)
	}
}
