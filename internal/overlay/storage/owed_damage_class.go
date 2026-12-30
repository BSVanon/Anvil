package storage

import "github.com/syndtr/goleveldb/leveldb/util"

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
