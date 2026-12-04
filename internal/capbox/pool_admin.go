package capbox

import (
	"errors"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// Operator view and suspend of one pool, by the pool ID an abuse report
// carries. The view holds no item content: owner, counts and bytes only. A
// suspended pool refuses claims with the answer an unknown pool gets, and
// refuses publishes and a new fallback with the owner's not-found answer.
// The owner can still delete items, clear the fallback and delete the pool.

// AdminPool is the operator's view of one pool.
type AdminPool struct {
	ID             string `json:"id"`
	Owner          string `json:"owner"`
	CreatedAt      int64  `json:"created_at"`
	Items          int    `json:"items"`
	Bytes          int64  `json:"bytes"`
	HasFallback    bool   `json:"has_fallback"`
	Suspended      bool   `json:"suspended"`
	OwnerSuspended bool   `json:"owner_suspended"`
}

// AdminPool describes one pool for the operator.
func (s *Store) AdminPool(id string) (AdminPool, error) {
	if !validID(id) {
		return AdminPool{}, ErrPoolNotFound
	}
	rec, ok, err := s.getPool(id)
	if err != nil {
		return AdminPool{}, err
	}
	if !ok {
		return AdminPool{}, ErrPoolNotFound
	}
	out := AdminPool{
		ID: rec.ID, Owner: rec.Owner, CreatedAt: rec.CreatedAt,
		Suspended: s.has(poolSuspendKey(id)), OwnerSuspended: s.has(suspendOwnerKey(rec.Owner)),
	}
	iter := s.db.NewIterator(util.BytesPrefix(poolItemPrefix(id)), nil)
	defer iter.Release()
	for iter.Next() {
		out.Items++
		out.Bytes += int64(len(iter.Value()))
	}
	if err := iter.Error(); err != nil {
		return AdminPool{}, err
	}
	fallback, err := s.db.Get(poolFallbackKey(id), nil)
	switch {
	case err == nil:
		out.HasFallback = true
		out.Bytes += int64(len(fallback))
	case !errors.Is(err, leveldb.ErrNotFound):
		return AdminPool{}, err
	}
	return out, nil
}

// SuspendPool suspends one pool.
func (s *Store) SuspendPool(id string) error { return s.setPoolSuspended(id, true) }

// ResumePool lifts a pool suspension.
func (s *Store) ResumePool(id string) error { return s.setPoolSuspended(id, false) }

func (s *Store) setPoolSuspended(id string, suspended bool) error {
	if !validID(id) {
		return ErrPoolNotFound
	}
	rec, ok, err := s.getPool(id)
	if err != nil {
		return err
	}
	if !ok {
		return ErrPoolNotFound
	}
	lock := s.ownerLock(rec.Owner)
	lock.Lock()
	defer lock.Unlock()
	if _, ok, err := s.getPool(id); err != nil {
		return err
	} else if !ok {
		return ErrPoolNotFound
	}
	if suspended {
		return s.db.Put(poolSuspendKey(id), formatUnix(s.now()), nil)
	}
	return s.db.Delete(poolSuspendKey(id), nil)
}
