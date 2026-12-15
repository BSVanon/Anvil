package storage

import (
	"fmt"

	"github.com/BSVanon/Anvil/internal/beefnorm"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// safeNewBeefFromBytes parses a stored blob so that one corrupt blob cannot
// crash a whole lookup: a panic becomes an error the caller skips. go-sdk
// v1.2.x panicked on an out-of-range BUMP index; v1.7.7 returns an ordinary
// error, and no known input reaches the recover now.
var newBeefFromBytes = transaction.NewBeefFromBytes

func safeNewBeefFromBytes(blob []byte) (beef *transaction.Beef, err error) {
	defer func() {
		if r := recover(); r != nil {
			beef, err = nil, fmt.Errorf("BEEF parse panicked: %v", r)
		}
	}()
	return newBeefFromBytes(blob)
}

// The parser variables let tests exercise the panic guard.
var beefnormParse = beefnorm.Parse
var beefnormParseSubject = beefnorm.ParseSubject

// normalizedBeefFromBytes returns a stored BEEF with beefnorm's canonical
// proofs. BEEFs written before beefnorm existed can otherwise reach the
// engine's MergeBeef with incompatible proof shapes and panic there. A
// non-nil subject is the txid implied by the storage key.
func normalizedBeefFromBytes(blob []byte, subject *chainhash.Hash) (beef *transaction.Beef, err error) {
	defer func() {
		if r := recover(); r != nil {
			beef, err = nil, fmt.Errorf("BEEF parse panicked: %v", r)
		}
	}()
	var n *beefnorm.BEEF
	if subject != nil {
		n, err = beefnormParseSubject(blob, *subject)
	} else {
		n, err = beefnormParse(blob)
	}
	if err != nil {
		return nil, fmt.Errorf("normalize: %w", err)
	}
	return n.Beef, nil
}

// StorableBEEFBytes serialises a BEEF exactly as overlay storage charges it:
// V2 after cloning, because the engine can reuse its BEEF for other topics.
// When subject is held as a full transaction it is emitted last; nil retains
// the legacy arbitrary order for callers that only measure the byte length.
func StorableBEEFBytes(beef *transaction.Beef, subject *chainhash.Hash) ([]byte, error) {
	b := beef.Clone()
	b.Version = transaction.BEEF_V2
	if subject != nil {
		if entry := b.Transactions[*subject]; entry != nil && entry.Transaction != nil {
			b.NewestTxID = subject
		}
	}
	return b.Bytes()
}

// Keep the package-local name for existing storage tests and fault hooks. It
// aliases the exported implementation; there is one serialization path.
var storableBeefBytes = func(beef *transaction.Beef) ([]byte, error) {
	return StorableBEEFBytes(beef, nil)
}
