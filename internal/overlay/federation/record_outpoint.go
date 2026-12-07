package federation

import (
	"encoding/hex"
	"math"

	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/types"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// recordOutpoint reads the outpoint a SHIP/SLAP lookup record names. The
// library stores a record's txid as the hash bytes in memory order, which is
// the reverse of the display order, so the hex is copied into the hash and
// never parsed as a display txid. It reports false for bad hex, a wrong
// length, or an index outside the uint32 range.
func recordOutpoint(txid string, index int) (*transaction.Outpoint, bool) {
	raw, err := hex.DecodeString(txid)
	if err != nil || len(raw) != chainhash.HashSize || index < 0 || index > math.MaxUint32 {
		return nil, false
	}
	var hash chainhash.Hash
	copy(hash[:], raw)
	return &transaction.Outpoint{Txid: hash, Index: uint32(index)}, true // #nosec G115 -- range checked above.
}

// referenceOutpoint reads a lookup reference the same way.
func referenceOutpoint(ref types.UTXOReference) (*transaction.Outpoint, bool) {
	return recordOutpoint(ref.Txid, ref.OutputIndex)
}
