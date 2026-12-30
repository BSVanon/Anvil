package storage

import (
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// AbandonedLookup identifies a terminal replay failure. An empty service
// identifies a failure in the stored admission before any lookup was called.
type AbandonedLookup struct {
	Vout         uint32          `json:"vout"`
	Service      string          `json:"service"`
	ErrorClass   string          `json:"error_class"`
	Correction   bool            `json:"correction,omitempty"`
	SpendingTxid *chainhash.Hash `json:"spending_txid,omitempty"`
}

func sameSpendingBEEFDamage(prior, next AbandonedLookup) bool {
	if prior.ErrorClass != AbandonmentUnreadableSpendBEEF || next.ErrorClass != AbandonmentUnreadableSpendBEEF {
		return false
	}
	if prior.SpendingTxid == nil || next.SpendingTxid == nil {
		return prior.Vout == next.Vout
	}
	return *prior.SpendingTxid == *next.SpendingTxid
}

func pairWideAbandonment(class string) bool {
	switch class {
	case AbandonmentLegacyWithoutBEEF, AbandonmentUnreadableBEEF, AbandonmentMissingBEEF:
		return true
	default:
		return false
	}
}

// IsPrimaryDamageClass identifies dispositions that do not replay admissions.
func IsPrimaryDamageClass(class string) bool {
	switch class {
	case AbandonmentDamagedParent, AbandonmentDamagedOutput, AbandonmentDamagedConsumed,
		AbandonmentDamagedDeclared, AbandonmentDamagedIndex, AbandonmentDamagedFence, AbandonmentUndecodable,
		AbandonmentUnreadableBEEF, AbandonmentUnreadableSpendBEEF, AbandonmentMissingBEEF,
		"mismatched_admission_output":
		return true
	default:
		return false
	}
}

// CompletionDamageKinds returns fixed classifications from the bounded active
// history without changing that history or returning stored identifiers.
func (s *Storage) CompletionDamageKinds() (primary, declared, bookkeeping bool, err error) {
	iter := s.db.NewIterator(util.BytesPrefix([]byte(abandonmentListPrefix)), nil)
	defer iter.Release()
	for iter.Next() {
		entry, err := decodeAbandonment(iter.Key(), iter.Value())
		if err != nil {
			return false, false, false, err
		}
		primary = primary || IsPrimaryDamageClass(entry.ErrorClass)
		declared = declared || entry.ErrorClass == AbandonmentDamagedDeclared
		bookkeeping = bookkeeping || entry.ErrorClass == AbandonmentBookkeepingReset
	}
	return primary, declared, bookkeeping, iter.Error()
}
