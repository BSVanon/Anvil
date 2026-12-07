package envelope

import (
	"encoding/json"
	"log/slog"
	"time"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// pruneExpiredPins deletes lapsed pins and recounts the live expiring ones.
// A scan that ends on a read fault never records its (under)count: the count
// is left unloaded so the next count rescans the store.
func (s *Store) pruneExpiredPins() {
	s.pinMu.Lock()
	defer s.pinMu.Unlock()
	nowMs := time.Now().UnixMilli()
	batch := new(leveldb.Batch)
	live := 0
	iter := s.db.NewIterator(util.BytesPrefix(prefixRulePin), nil)
	for iter.Next() {
		var pin RulePin
		if json.Unmarshal(iter.Value(), &pin) != nil {
			continue
		}
		switch {
		case pin.expired(nowMs):
			batch.Delete(append([]byte{}, iter.Key()...))
		case pin.ExpiresAtMs != 0:
			live++
		}
	}
	scanErr := iter.Error()
	iter.Release()
	if scanErr == nil && testPinCountIterErr != nil { // test seam
		scanErr = testPinCountIterErr()
	}
	if scanErr != nil {
		// live is an undercount. Pins found expired are still deleted (a
		// deletion that happened is consistent with an unloaded count); the
		// message carries no raw error text.
		s.pinCount.loaded = false
		if batch.Len() > 0 {
			_ = s.db.Write(batch, nil)
		}
		slog.Warn("expiring topic-rule pin recount failed (store read error); the count will be retried")
		return
	}
	if batch.Len() > 0 && s.db.Write(batch, nil) != nil {
		return
	}
	s.pinCount.n, s.pinCount.loaded = live, true
}
