package storage

import (
	"testing"

	"github.com/BSVanon/Anvil/internal/beefnorm"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func TestNormalizedBEEFPanicNamesOnlyItsType(t *testing.T) {
	original := beefnormParseSubject
	t.Cleanup(func() { beefnormParseSubject = original })
	beefnormParseSubject = func([]byte, chainhash.Hash) (*beefnorm.BEEF, error) {
		panic("normalization-panic-marker")
	}
	got, err := normalizedBeefFromBytes(nil, &chainhash.Hash{})
	if got != nil || err == nil || err.Error() != "BEEF parse panicked: string" {
		t.Fatalf("normalized BEEF = %v, error = %v", got, err)
	}
}

func TestGuardedMergePanicNamesOnlyItsType(t *testing.T) {
	original := mergeBeef
	t.Cleanup(func() { mergeBeef = original })
	mergeBeef = func(*transaction.Beef, *transaction.Beef) error {
		panic("merge-panic-marker")
	}
	if err := guardedMergeBeef(transaction.NewBeef(), transaction.NewBeef()); err == nil || err.Error() != "BEEF merge panicked: string" {
		t.Fatalf("merge error = %v", err)
	}
}
