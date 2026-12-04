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

// sweepTollQuotes examines a fixed number of durable bindings. It runs on
// open and is otherwise gated to one pass per minute, advancing a cursor so
// live queues that stop quoting cannot pin old bindings behind newer ones.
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
		if json.Unmarshal(iter.Value(), &quote) != nil || now.Unix() >= quote.ExpiresAt || (!force && quote.Used) {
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
