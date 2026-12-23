package storage

import "github.com/bsv-blockchain/go-sdk/chainhash"

// maxUnreadableBEEF bounds the set of unreadable records the node remembers, so
// a store full of corrupt records cannot grow it without limit.
const maxUnreadableBEEF = 4096

// noteUnreadableBEEF records that the BEEF stored for txid could not be read
// back, the answer a read gets for it being skipped or refused. The same
// transaction counts once however often it is read.
func (s *Storage) noteUnreadableBEEF(txid *chainhash.Hash) {
	if txid == nil {
		return
	}
	s.unreadableMu.Lock()
	defer s.unreadableMu.Unlock()
	if s.unreadableBEEF == nil {
		s.unreadableBEEF = make(map[chainhash.Hash]struct{})
	}
	if len(s.unreadableBEEF) < maxUnreadableBEEF {
		s.unreadableBEEF[*txid] = struct{}{}
	}
}

// UnreadableBEEF is how many distinct stored BEEF records a read found
// undecodable since this process started, up to 4096. It holds no txid and no
// content.
func (s *Storage) UnreadableBEEF() int {
	s.unreadableMu.Lock()
	defer s.unreadableMu.Unlock()
	return len(s.unreadableBEEF)
}
