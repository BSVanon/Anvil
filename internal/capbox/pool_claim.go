package capbox

import (
	"errors"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// Claim kinds: what a served claim took.
const (
	ClaimSingleUse = "single_use"
	ClaimFallback  = "fallback"
)

// ClaimRequest is one claim. Client is a limiter key the API derives from the
// connection; it is held in memory by the limiter and never stored or logged.
// Capability is the secret of one of the pool owner's queues, or empty.
type ClaimRequest struct {
	Pool       string
	Capability string
	Client     string
	// Factor is how many ordinary clients the Client key stands for, 1 when
	// unset: a shared key (requests that carry no client address) is given
	// that many times one client's claim rate.
	Factor int
}

// Claim is a served claim: the item's opaque bytes and which kind it was.
type Claim struct {
	Item []byte
	Kind string
}

// Claim serves one claim.
//
// The client limit comes first, so an address that is over its rate learns
// nothing about any pool. Then an unknown or malformed pool, a suspended pool
// and a suspended owner's pool get ErrPoolRefused: one answer for all of them.
// The pool's own limit is checked once the pool is known to exist and before
// the owner's lock is taken, so a claim flood never waits on, or delays, the
// queue sends that share the lock stripe.
//
// A capability that matches a live, capability-mode queue of the pool's owner
// takes one single-use item: the read and the delete are one synced LevelDB
// batch under the owner's lock, so no item is served twice, even after a host
// crash. A secure-on-first-use queue never qualifies: the claim route carries
// no signature to check its bound key against. Everything else (no
// capability, an invalid one, a valid one for another owner's queue, or no
// single-use item left) gets the fallback. A missing fallback is
// ErrPoolEmpty. Nothing in the result depends on whether a presented
// capability was valid, except which item it is.
func (s *Store) Claim(req ClaimRequest) (Claim, error) {
	if ok, wait := s.pools.ip.take(req.Client, s.opts.PoolClaimsPerIPPerMinute*max(1, req.Factor)); !ok {
		return Claim{}, &ClaimLimitedError{RetryAfter: wait}
	}
	if !validID(req.Pool) {
		return Claim{}, ErrPoolRefused
	}
	pre, ok, err := s.getPool(req.Pool)
	if err != nil {
		return Claim{}, err
	}
	if !ok || s.poolSuspended(pre) {
		return Claim{}, ErrPoolRefused
	}
	if ok, wait := s.pools.pool.take(pre.ID, s.opts.PoolClaimsPerMinute); !ok {
		return Claim{}, &ClaimLimitedError{RetryAfter: wait}
	}
	lock := s.ownerLock(pre.Owner)
	lock.Lock()
	defer lock.Unlock()
	// Re-read under the owner lock: a delete or suspension that landed since
	// is honoured.
	rec, ok, err := s.getPool(req.Pool)
	if err != nil {
		return Claim{}, err
	}
	if !ok || s.poolSuspended(rec) {
		return Claim{}, ErrPoolRefused
	}
	if req.Capability != "" {
		matched, err := s.capabilityMatches(rec.Owner, req.Capability)
		if err != nil {
			return Claim{}, err
		}
		if matched {
			item, ok, err := s.takeItem(rec)
			if err != nil {
				return Claim{}, err
			}
			if ok {
				return Claim{Item: item, Kind: ClaimSingleUse}, nil
			}
		}
	}
	fallback, err := s.db.Get(poolFallbackKey(rec.ID), nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return Claim{}, ErrPoolEmpty
	}
	if err != nil {
		return Claim{}, err
	}
	return Claim{Item: fallback, Kind: ClaimFallback}, nil
}

// poolSuspended reports whether the pool, or its owner, is suspended.
func (s *Store) poolSuspended(rec *poolRecord) bool {
	return s.has(suspendOwnerKey(rec.Owner)) || s.has(poolSuspendKey(rec.ID))
}

// capabilityMatches reports whether secret is accepted by a live, unsuspended,
// capability-mode queue of owner that is not secure-on-first-use. Callers hold
// the owner's lock.
func (s *Store) capabilityMatches(owner, secret string) (bool, error) {
	recs, err := s.ownerRecords(owner)
	if err != nil {
		return false, err
	}
	presented := hashSecret(secret)
	now := s.now()
	matchedAny := false
	for _, rec := range recs {
		// Every queue gets the same comparison work; none stops early.
		matched := matchSecret(presented, rec.Secrets, now)
		if matched && rec.Kind == KindQueue && rec.Mode == ModeCapability && !rec.SecureFirstUse && rec.BoundKeyHash == "" && rec.live(now) && !s.has(suspendBoxKey(rec.ID)) {
			matchedAny = true
		}
	}
	return matchedAny, nil
}

// takeItem removes and returns one single-use item, and takes its bytes off
// the totals, in one synced batch.
func (s *Store) takeItem(rec *poolRecord) ([]byte, bool, error) {
	iter := s.db.NewIterator(util.BytesPrefix(poolItemPrefix(rec.ID)), nil)
	defer iter.Release()
	if !iter.Next() {
		return nil, false, iter.Error()
	}
	key := append([]byte(nil), iter.Key()...)
	item := append([]byte(nil), iter.Value()...)
	batch := new(leveldb.Batch)
	batch.Delete(key)
	if err := s.commitPool(batch, rec.Owner, -int64(len(item)), true); err != nil {
		return nil, false, err
	}
	return item, true, nil
}
