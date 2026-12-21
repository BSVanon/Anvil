package capbox

// Toll pools: the owner claim pool a paid queue hands toll key IDs out of,
// and the paid-queue lookups the public send route dispatches on.

import (
	"github.com/syndtr/goleveldb/leveldb/util"
)

// QueueMode returns a queue's stored mode. It is used only to choose the
// already-registered public route's admission path.
func (s *Store) QueueMode(id string) string {
	rec, ok, err := s.getRecord(id)
	if err != nil || !ok || rec.Kind != KindQueue {
		return ""
	}
	return rec.Mode
}

// PaidQueue reports, from one read, whether id names a paid-mode queue and
// whether payment work may begin for it now. A queue's mode never changes,
// so paid is stable for its life; active is not (suspension, expiry,
// revocation).
func (s *Store) PaidQueue(id string) (paid, active bool) {
	rec, ok, err := s.getRecord(id)
	if err != nil || !ok || rec.Kind != KindQueue || rec.Mode != ModePaid {
		return false, false
	}
	return true, rec.live(s.now()) && !s.has(suspendBoxKey(id)) && !s.has(suspendOwnerKey(rec.Owner))
}

// VisitActivePaidQueues visits queue IDs for which payment work can begin.
func (s *Store) VisitActivePaidQueues(visit func(id string)) {
	iter := s.db.NewIterator(util.BytesPrefix([]byte(prefixBox)), nil)
	defer iter.Release()
	for iter.Next() {
		id := string(iter.Key()[len(prefixBox):])
		if _, active := s.PaidQueue(id); active {
			visit(id)
		}
	}
}

// validTollItem reports whether an item can be a toll pool item of owner: a
// BRC-29 key ID whose derived script is not the node's own payee (checked
// again at quote, since the payee can change).
func (s *Store) validTollItem(owner string, item []byte) bool {
	if !validTollKeyID(item) {
		return false
	}
	_, err := s.derivedTollScript(owner, item)
	return err == nil
}

// validateTollPool checks pool ownership and every already-published item
// before an owner can attach it to a paid queue: each must be a valid key ID,
// and no two may hold the same bytes, since a repeated key ID would be handed
// out to two payers. Callers hold the owner lock.
func (s *Store) validateTollPool(rec *record) error {
	if rec.TollSats == 0 {
		return nil
	}
	pool, err := s.ownedPool(rec.Owner, rec.TollPoolID)
	if err != nil || s.poolSuspended(pool) {
		return ErrInvalidOption
	}
	seen := tollItemSet{}
	iter := s.db.NewIterator(util.BytesPrefix(poolItemPrefix(pool.ID)), nil)
	defer iter.Release()
	for iter.Next() {
		if !s.validTollItem(rec.Owner, iter.Value()) || !seen.add(iter.Value()) {
			return ErrTollScriptInvalid
		}
	}
	return iter.Error()
}

// checkTollPublish checks items published to a pool a paid queue uses for
// tolls: each must be a valid key ID, and none may repeat another item or an
// item the pool already holds. Callers hold the owner lock.
func (s *Store) checkTollPublish(owner, pool string, items [][]byte) error {
	seen := make(tollItemSet, len(items))
	for _, item := range items {
		if !s.validTollItem(owner, item) || !seen.add(item) {
			return ErrTollScriptInvalid
		}
	}
	iter := s.db.NewIterator(util.BytesPrefix(poolItemPrefix(pool)), nil)
	defer iter.Release()
	for iter.Next() {
		if seen.has(iter.Value()) {
			return ErrTollScriptInvalid
		}
	}
	return iter.Error()
}

// tollItemSet holds key IDs already seen. It holds at most a pool's item cap
// of valid key IDs, each at most MaxTollKeyIDBytes.
type tollItemSet map[string]struct{}

// add records item and reports false when it was already there.
func (set tollItemSet) add(item []byte) bool {
	if set.has(item) {
		return false
	}
	set[string(item)] = struct{}{}
	return true
}

func (set tollItemSet) has(item []byte) bool {
	_, ok := set[string(item)]
	return ok
}

// poolUsedForToll reports whether a live paid queue references pool. Callers
// hold the owner's lock.
func (s *Store) poolUsedForToll(owner, pool string) (bool, error) {
	recs, err := s.ownerRecords(owner)
	if err != nil {
		return false, err
	}
	for _, rec := range recs {
		if rec.Kind == KindQueue && rec.Mode == ModePaid && rec.TollSats > 0 && rec.TollPoolID == pool && rec.live(s.now()) {
			return true, nil
		}
	}
	return false, nil
}
