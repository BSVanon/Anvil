package capbox

// Toll pools: the owner claim pool a paid queue hands toll scripts out of,
// and the paid-queue lookups the public send route dispatches on.

import (
	"bytes"

	bsvscript "github.com/bsv-blockchain/go-sdk/script"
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

func validTollScript(item []byte) bool {
	if len(item) == 0 || len(item) > MaxTollScriptBytes {
		return false
	}
	script := bsvscript.Script(item)
	return script.IsP2PKH()
}

func (s *Store) validTollScript(item []byte) bool {
	return validTollScript(item) && !bytes.Equal(item, s.opts.TollForbiddenScript)
}

// validateTollPool checks pool ownership and every already-published item
// before an owner can attach it to a paid queue: each must be a valid toll
// script, and no two may hold the same bytes, since a repeated script would
// be handed out to two payers. Callers hold the owner lock.
func (s *Store) validateTollPool(rec *record) error {
	if rec.TollSats == 0 {
		return nil
	}
	pool, err := s.ownedPool(rec.Owner, rec.TollPoolID)
	if err != nil || s.poolSuspended(pool) {
		return ErrInvalidOption
	}
	seen := tollScriptSet{}
	iter := s.db.NewIterator(util.BytesPrefix(poolItemPrefix(pool.ID)), nil)
	defer iter.Release()
	for iter.Next() {
		if !s.validTollScript(iter.Value()) || !seen.add(iter.Value()) {
			return ErrTollScriptInvalid
		}
	}
	return iter.Error()
}

// checkTollPublish checks items published to a pool a paid queue uses for
// tolls: each must be a valid toll script, and none may repeat another item
// or an item the pool already holds. Callers hold the owner lock.
func (s *Store) checkTollPublish(pool string, items [][]byte) error {
	seen := make(tollScriptSet, len(items))
	for _, item := range items {
		if !s.validTollScript(item) || !seen.add(item) {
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

// tollScriptSet holds script bytes already seen. It holds at most a pool's
// item cap of valid toll scripts, each at most MaxTollScriptBytes.
type tollScriptSet map[string]struct{}

// add records script and reports false when it was already there.
func (set tollScriptSet) add(script []byte) bool {
	if set.has(script) {
		return false
	}
	set[string(script)] = struct{}{}
	return true
}

func (set tollScriptSet) has(script []byte) bool {
	_, ok := set[string(script)]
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
