package capbox

import (
	"encoding/json"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// Quote atomically takes a single-use toll key ID, derives its script for the
// queue owner and stores the binding with its expiry-index key. A paid queue
// without an owner toll still gets a durable one-use quote. At the binding
// cap it refuses before any pool item is taken, and so does a quote that
// would push the queue owner past their share of it (TollMaxBindingsPerOwner),
// with the same answer and no effect on any other owner.
func (s *Store) Quote(queue, client string) (TollQuote, error) {
	pre, ok, err := s.getRecord(queue)
	if err != nil {
		return TollQuote{}, err
	}
	if !ok || pre.Kind != KindQueue || pre.Mode != ModePaid || !pre.live(s.now()) ||
		s.has(suspendBoxKey(queue)) || s.has(suspendOwnerKey(pre.Owner)) {
		return TollQuote{}, ErrRefused
	}
	if ok, wait := s.tolls.ip.take(client, s.opts.TollQuotesPerIPPerMinute); !ok {
		return TollQuote{}, quoteLimited(wait)
	}
	if ok, wait := s.tolls.queue.take(queue, s.opts.TollQuotesPerMinute); !ok {
		return TollQuote{}, quoteLimited(wait)
	}
	lock := s.ownerLock(pre.Owner)
	lock.Lock()
	defer lock.Unlock()
	rec, ok, err := s.getRecord(queue)
	if err != nil {
		return TollQuote{}, err
	}
	if !ok || rec.Owner != pre.Owner || rec.Kind != KindQueue || rec.Mode != ModePaid || !rec.live(s.now()) ||
		s.has(suspendBoxKey(queue)) || s.has(suspendOwnerKey(rec.Owner)) {
		return TollQuote{}, ErrRefused
	}
	if !s.reserveBinding(rec.Owner) {
		return TollQuote{}, &QuoteLimitedError{RetryAfter: tollCapRetryAfter}
	}
	quote, err := s.quoteReserved(rec)
	if err != nil {
		s.releaseBindings(map[string]int{rec.Owner: 1})
		return TollQuote{}, err
	}
	return quote, nil
}

// quoteReserved builds and commits the quote once a binding slot is held.
func (s *Store) quoteReserved(rec *record) (TollQuote, error) {
	now := s.now()
	ttl := s.tollQuoteTTLSeconds()
	expires := now + ttl
	batch := new(leveldb.Batch)
	var script, item []byte
	if rec.TollSats > 0 {
		pool, exists, getErr := s.getPool(rec.TollPoolID)
		if getErr != nil {
			return TollQuote{}, getErr
		}
		if !exists || pool.Owner != rec.Owner || s.poolSuspended(pool) {
			return TollQuote{}, ErrTollPoolEmpty
		}
		key, first, found, takeErr := s.firstTollItem(pool.ID)
		if takeErr != nil {
			return TollQuote{}, takeErr
		}
		if !found {
			return TollQuote{}, ErrTollPoolEmpty
		}
		derived, deriveErr := s.derivedTollScript(rec.Owner, first)
		if deriveErr != nil {
			return TollQuote{}, deriveErr
		}
		script, item = derived, first
		batch.Delete(key)
	}
	quoteID, err := s.newTollQuoteID(rec.ID, rec.TollSats)
	if err != nil {
		return TollQuote{}, err
	}
	binding := tollQuoteRecord{Script: script, KeyID: string(item), Owner: rec.Owner, ExpiresAt: expires, RetireAt: expires + ttl}
	raw, err := json.Marshal(binding)
	if err != nil {
		return TollQuote{}, err
	}
	batch.Put(tollQuoteKey(rec.ID, quoteID), raw)
	batch.Put(tollExpiryKey(binding.RetireAt, rec.ID, quoteID), nil)
	if err := s.commitPool(batch, rec.Owner, -int64(len(item)), true); err != nil {
		return TollQuote{}, err
	}
	return TollQuote{ID: quoteID, QueueID: rec.ID, TollSats: rec.TollSats, Script: script, ExpiresAt: expires}, nil
}

func (s *Store) firstTollItem(pool string) (key, item []byte, ok bool, err error) {
	iter := s.db.NewIterator(util.BytesPrefix(poolItemPrefix(pool)), nil)
	defer iter.Release()
	if !iter.Next() {
		return nil, nil, false, iter.Error()
	}
	return append([]byte(nil), iter.Key()...), append([]byte(nil), iter.Value()...), true, nil
}
