package capbox

// Claim pools: an owner publishes opaque items to a pool on this node and
// other people claim them. A pool holds single-use items and at most one
// reusable fallback. A claim that presents one of the owner's queue
// capabilities takes one single-use item, atomically, so no item is handed out
// twice. Every other claim (none, an invalid one, one for another owner's
// queue) gets the fallback. The fallback is never consumed.
//
// Privacy boundary, as for queues:
//
//   - items are opaque bytes, except that items published while a paid queue
//     uses the pool for tolls are checked for the standard P2PKH shape and
//     for repeated bytes;
//   - a claim stores nothing about the claimant: the client key the API hands
//     the limiter lives in memory only, in a token bucket that is swept when
//     idle;
//   - this package logs nothing;
//   - pool data never leaves this node: the store has no mesh dependency.
//
// Keys live in the same LevelDB as the boxes, under their own prefixes:
//
//	cp/p/<pool>            pool record (JSON)
//	cp/po/<owner>/<pool>   owner index (empty value)
//	cp/i/<pool>/<item>     one single-use item (raw bytes)
//	cp/f/<pool>            the reusable fallback (raw bytes)
//	cp/sp/<pool>           operator suspension of one pool (unix time)
//	cp/ob/<owner>          bytes the owner's pools hold (8 bytes)
//	cp/nb                  bytes all pools hold (8 bytes)

import (
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/syndtr/goleveldb/leveldb"
)

const (
	prefixPool         = "cp/p/"
	prefixPoolOwner    = "cp/po/"
	prefixPoolItem     = "cp/i/"
	prefixPoolFallback = "cp/f/"
	prefixPoolSuspend  = "cp/sp/"
	prefixPoolOwnerSum = "cp/ob/"
	keyPoolNodeSum     = "cp/nb"
)

func poolKey(id string) []byte             { return []byte(prefixPool + id) }
func poolOwnerKey(owner, id string) []byte { return []byte(prefixPoolOwner + owner + "/" + id) }
func poolOwnerPrefix(owner string) []byte  { return []byte(prefixPoolOwner + owner + "/") }
func poolItemKey(pool, item string) []byte { return []byte(prefixPoolItem + pool + "/" + item) }
func poolItemPrefix(pool string) []byte    { return []byte(prefixPoolItem + pool + "/") }
func poolFallbackKey(pool string) []byte   { return []byte(prefixPoolFallback + pool) }
func poolSuspendKey(pool string) []byte    { return []byte(prefixPoolSuspend + pool) }
func poolOwnerSumKey(owner string) []byte  { return []byte(prefixPoolOwnerSum + owner) }
func poolNodeSumKey() []byte               { return []byte(keyPoolNodeSum) }

// Pool defaults (the [capbox] pool_* keys).
const (
	DefaultPoolsPerOwner       = 16
	DefaultPoolMaxItems        = 1000
	DefaultPoolMaxItemBytes    = 16 << 10
	DefaultPoolClaimsPerMinute = 120
	DefaultPoolClaimsPerIP     = 30
	DefaultPoolOwnerMaxBytes   = 64 << 20
	DefaultPoolMaxStoreBytes   = 1 << 30
)

// Pool errors. ErrPoolRefused is the one answer for a claim on an unknown or
// malformed pool or a suspended owner's pool.
var (
	ErrPoolRefused  = errors.New("capbox: pool refused")
	ErrPoolEmpty    = errors.New("capbox: pool empty")
	ErrPoolNotFound = errors.New("capbox: pool not found")
	ErrPoolLimit    = errors.New("capbox: pool limit reached")
	ErrPoolFull     = errors.New("capbox: pool full")
	// ErrPoolStoreFull is the node-wide pool byte cap.
	ErrPoolStoreFull = errors.New("capbox: pool store full")
	ErrItemInvalid   = errors.New("capbox: item must be non-empty")
	ErrItemTooLarge  = errors.New("capbox: item too large")
	ErrClaimLimited  = errors.New("capbox: claim rate limited")
)

// ClaimLimitedError is ErrClaimLimited with how long until a claim can be
// served again at the configured rate.
type ClaimLimitedError struct{ RetryAfter time.Duration }

func (e *ClaimLimitedError) Error() string { return ErrClaimLimited.Error() }
func (e *ClaimLimitedError) Unwrap() error { return ErrClaimLimited }

// poolRecord is a pool as stored.
type poolRecord struct {
	ID        string `json:"id"`
	Owner     string `json:"owner"`
	CreatedAt int64  `json:"created_at"`
}

// poolState is the pool part of a Store: claim limiters, in memory.
type poolState struct {
	pool *rateLimiter // per pool
	ip   *rateLimiter // per client key; never stored or logged

	// sumMu serializes the read-check-write of the byte totals, which every
	// pool write takes after the owner's lock.
	sumMu sync.Mutex
	// writeHook, set by tests, sees every pool write and whether it is synced.
	writeHook func(sync bool)
	// writeError injects a failure immediately before the atomic DB write.
	writeError func() error
}

func (s *Store) initPools() {
	s.pools = poolState{pool: newRateLimiter(s.opts.Now), ip: newRateLimiter(s.opts.Now)}
}

// normalizePool fills the pool options left zero.
func (o Options) normalizePool() Options {
	if o.PoolsPerOwner <= 0 {
		o.PoolsPerOwner = DefaultPoolsPerOwner
	}
	if o.PoolMaxItems <= 0 {
		o.PoolMaxItems = DefaultPoolMaxItems
	}
	if o.PoolMaxItemBytes <= 0 {
		o.PoolMaxItemBytes = DefaultPoolMaxItemBytes
	}
	if o.PoolClaimsPerMinute <= 0 {
		o.PoolClaimsPerMinute = DefaultPoolClaimsPerMinute
	}
	if o.PoolOwnerMaxBytes <= 0 {
		o.PoolOwnerMaxBytes = DefaultPoolOwnerMaxBytes
	}
	if o.PoolMaxStoreBytes <= 0 {
		o.PoolMaxStoreBytes = DefaultPoolMaxStoreBytes
	}
	if o.PoolClaimsPerIPPerMinute <= 0 {
		o.PoolClaimsPerIPPerMinute = DefaultPoolClaimsPerIP
	}
	return o
}

func (s *Store) getPool(id string) (*poolRecord, bool, error) {
	raw, err := s.db.Get(poolKey(id), nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var rec poolRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, false, err
	}
	return &rec, true, nil
}

// ownedPool returns the pool when owner holds it; ErrPoolNotFound otherwise.
func (s *Store) ownedPool(owner, id string) (*poolRecord, error) {
	if !validID(id) {
		return nil, ErrPoolNotFound
	}
	rec, ok, err := s.getPool(id)
	if err != nil {
		return nil, err
	}
	if !ok || rec.Owner != owner {
		return nil, ErrPoolNotFound
	}
	return rec, nil
}
