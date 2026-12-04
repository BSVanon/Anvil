package capbox

import (
	"encoding/json"
	"time"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

const (
	tollSweepLimit    = 128
	tollSweepInterval = time.Minute
)

func (s *Store) deleteTollQuotePrefix(batch *leveldb.Batch, queue string) error {
	iter := s.db.NewIterator(util.BytesPrefix(tollQuotePrefix(queue)), nil)
	defer iter.Release()
	for iter.Next() {
		batch.Delete(append([]byte(nil), iter.Key()...))
	}
	return iter.Error()
}

// tollQuoteTTLSeconds is the quote TTL in whole seconds, at least one.
func (s *Store) tollQuoteTTLSeconds() int64 {
	ttl := int64(s.opts.TollQuoteTTL.Seconds())
	if ttl < 1 {
		ttl = 1
	}
	return ttl
}

// tollQuoteRetired is the one retention rule for bindings: every binding,
// used or not, is kept until its expiry plus one quote TTL, so a presented
// quote gets its exact answer (used or expired) until then; from then on it
// is retired, deleted by the sweeps and the per-queue prune alike, and a
// presented quote is unknown whether or not it has been deleted yet.
func (s *Store) tollQuoteRetired(quote tollQuoteRecord, now int64) bool {
	return now-s.tollQuoteTTLSeconds() >= quote.ExpiresAt
}

// sweepTollQuotes deletes retired bindings (tollQuoteRetired), examining a
// fixed number per pass. It runs on open (force) and is otherwise gated to
// one pass per minute, advancing a cursor so live queues that stop quoting
// cannot pin old bindings behind newer ones. Both passes apply the same rule.
func (s *Store) sweepTollQuotes(force bool) error {
	s.tollSweepMu.Lock()
	defer s.tollSweepMu.Unlock()
	now := s.opts.Now()
	if !force && !s.tollSweepLast.IsZero() && now.Sub(s.tollSweepLast) < tollSweepInterval {
		return nil
	}
	prefix := []byte(prefixTollQuote)
	rng := util.BytesPrefix(prefix)
	if len(s.tollSweepCursor) > 0 {
		rng.Start = append(append([]byte(nil), s.tollSweepCursor...), 0)
	}
	iter := s.db.NewIterator(rng, nil)
	defer iter.Release()
	batch := new(leveldb.Batch)
	seen := 0
	var last []byte
	for seen < tollSweepLimit && iter.Next() {
		seen++
		last = append(last[:0], iter.Key()...)
		var quote tollQuoteRecord
		if json.Unmarshal(iter.Value(), &quote) != nil || s.tollQuoteRetired(quote, now.Unix()) {
			batch.Delete(append([]byte(nil), iter.Key()...))
		}
	}
	if err := iter.Error(); err != nil {
		return err
	}
	if batch.Len() > 0 {
		if err := s.db.Write(batch, nil); err != nil {
			return err
		}
	}
	if seen < tollSweepLimit {
		s.tollSweepCursor = nil
	} else {
		s.tollSweepCursor = append(s.tollSweepCursor[:0], last...)
	}
	s.tollSweepLast = now
	return nil
}
