package capbox

// Quote binding retention. Every binding is written with an expiry-index key
// in the same batch:
//
//	tqe/<retireAt, 8 bytes big-endian>/<queue>/<quote>
//
// so the sweep reads only what is due, oldest first, and the store counts its
// bindings exactly: the count is the number of index keys, read at open and
// kept in step with every write that adds or deletes one.

import (
	"encoding/binary"
	"encoding/json"
	"log"
	"time"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

const (
	tollSweepLimit    = 128
	tollSweepInterval = time.Minute
	tollSweepBudget   = 250 * time.Millisecond
	prefixTollExpiry  = "tqe/"
)

func tollExpiryKey(retireAt int64, queue, quote string) []byte {
	key := make([]byte, 0, len(prefixTollExpiry)+8+2+len(queue)+len(quote))
	key = append(key, prefixTollExpiry...)
	key = binary.BigEndian.AppendUint64(key, uint64(retireAt))
	key = append(key, '/')
	key = append(key, queue...)
	key = append(key, '/')
	return append(key, quote...)
}

// splitTollExpiryKey recovers the queue and quote of an index key.
func splitTollExpiryKey(key []byte) (queue, quote string, ok bool) {
	if len(key) < len(prefixTollExpiry)+8 {
		return "", "", false
	}
	rest := key[len(prefixTollExpiry)+8:]
	if len(rest) < 2 || rest[0] != '/' {
		return "", "", false
	}
	for i := 1; i < len(rest); i++ {
		if rest[i] == '/' {
			return string(rest[1:i]), string(rest[i+1:]), true
		}
	}
	return "", "", false
}

// reserveBinding takes one binding slot, or reports false at the cap.
func (s *Store) reserveBinding() bool {
	s.tolls.countMu.Lock()
	defer s.tolls.countMu.Unlock()
	if s.tolls.bindings >= s.opts.TollMaxBindings {
		return false
	}
	s.tolls.bindings++
	return true
}

func (s *Store) releaseBindings(n int) {
	s.tolls.countMu.Lock()
	s.tolls.bindings -= n
	s.tolls.countMu.Unlock()
}

// countTollBindings reads the binding count from the expiry index.
func (s *Store) countTollBindings() error {
	iter := s.db.NewIterator(util.BytesPrefix([]byte(prefixTollExpiry)), nil)
	defer iter.Release()
	n := 0
	for iter.Next() {
		n++
	}
	if err := iter.Error(); err != nil {
		return err
	}
	s.tolls.countMu.Lock()
	s.tolls.bindings = n
	s.tolls.countMu.Unlock()
	return nil
}

// tollBindingCount is the exact number of stored bindings.
func (s *Store) tollBindingCount() int {
	s.tolls.countMu.Lock()
	defer s.tolls.countMu.Unlock()
	return s.tolls.bindings
}

// deleteTollQuotePrefix adds to batch the deletion of every binding of queue
// with its index key, and returns those index keys. writeBindingDeletes takes
// off the count only those still present when the batch is written.
func (s *Store) deleteTollQuotePrefix(batch *leveldb.Batch, queue string) ([][]byte, error) {
	iter := s.db.NewIterator(util.BytesPrefix(tollQuotePrefix(queue)), nil)
	defer iter.Release()
	var indexed [][]byte
	for iter.Next() {
		batch.Delete(append([]byte(nil), iter.Key()...))
		var quote tollQuoteRecord
		if json.Unmarshal(iter.Value(), &quote) == nil && quote.RetireAt > 0 {
			idx := tollExpiryKey(quote.RetireAt, queue, string(iter.Key()[len(tollQuotePrefix(queue)):]))
			batch.Delete(idx)
			indexed = append(indexed, idx)
		}
	}
	return indexed, iter.Error()
}

// writeBindingDeletes writes a batch that deletes bindings, serialized with
// the used-mark write (markBindingUsed) and with every other binding delete.
// The count drops only by the index keys still present under that lock, so
// two deletes that read the same binding take it off the count once.
func (s *Store) writeBindingDeletes(batch *leveldb.Batch, indexKeys [][]byte) error {
	s.bindMu.Lock()
	defer s.bindMu.Unlock()
	present := 0
	for _, key := range indexKeys {
		ok, err := s.db.Has(key, nil)
		if err != nil {
			return err
		}
		if ok {
			present++
		}
	}
	if err := s.db.Write(batch, nil); err != nil {
		return err
	}
	s.releaseBindings(present)
	return nil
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
// used or not, is kept until its expiry plus one quote TTL (its RetireAt), so
// a presented quote gets its exact answer (used or expired) until then; from
// then on it is retired, deleted by the sweep, and a presented quote is
// unknown whether or not it has been deleted yet.
func (s *Store) tollQuoteRetired(quote tollQuoteRecord, now int64) bool {
	return now >= quote.RetireAt
}

// sweepTollQuotes deletes every retired binding. It runs on open (force) and
// is otherwise gated to one pass per minute. A pass walks the expiry index
// from its start up to now in batches of tollSweepLimit, until nothing due is
// left or the budget has passed; what remains is taken by the next pass.
func (s *Store) sweepTollQuotes(force bool) error {
	s.tollSweepMu.Lock()
	defer s.tollSweepMu.Unlock()
	now := s.opts.Now()
	if !force && !s.tollSweepLast.IsZero() && now.Sub(s.tollSweepLast) < tollSweepInterval {
		return nil
	}
	// The pass time is recorded whether or not the pass succeeds, so a
	// failing store is retried once an interval, not on every call.
	s.tollSweepLast = now
	err := s.sweepPass(now.Unix())
	if err != nil && !force {
		// A periodic pass runs inside ordinary requests; its failure only
		// leaves retired bindings for the next pass and never fails one.
		log.Printf("capbox: periodic toll binding sweep failed: %v", err)
		return nil
	}
	return err
}

func (s *Store) sweepPass(now int64) error {
	if s.testSweepError != nil {
		if err := s.testSweepError(); err != nil {
			return err
		}
	}
	return s.sweepDue(now)
}

func (s *Store) sweepDue(now int64) error {
	started := time.Now()
	rng := tollDueRange(now)
	for {
		keys, err := s.dueTollIndexKeys(rng, tollSweepLimit)
		if err != nil || len(keys) == 0 {
			return err
		}
		if err := s.writeBindingDeletes(tollDueBatch(keys), keys); err != nil {
			return err
		}
		if len(keys) < tollSweepLimit || time.Since(started) >= s.tollSweepBudget() {
			return nil
		}
	}
}

// tollDueRange is the index range of bindings retired at or before now.
func tollDueRange(now int64) *util.Range {
	limit := append([]byte(prefixTollExpiry), binary.BigEndian.AppendUint64(nil, uint64(now)+1)...)
	return &util.Range{Start: []byte(prefixTollExpiry), Limit: limit}
}

// tollDueBatch deletes the given index keys with the bindings they point at.
func tollDueBatch(keys [][]byte) *leveldb.Batch {
	batch := new(leveldb.Batch)
	for _, key := range keys {
		batch.Delete(key)
		if queue, quote, ok := splitTollExpiryKey(key); ok {
			batch.Delete(tollQuoteKey(queue, quote))
		}
	}
	return batch
}

func (s *Store) tollSweepBudget() time.Duration {
	if s.testSweepBudget > 0 {
		return s.testSweepBudget
	}
	return tollSweepBudget
}

func (s *Store) dueTollIndexKeys(rng *util.Range, max int) ([][]byte, error) {
	iter := s.db.NewIterator(rng, nil)
	defer iter.Release()
	var keys [][]byte
	for len(keys) < max && iter.Next() {
		keys = append(keys, append([]byte(nil), iter.Key()...))
	}
	return keys, iter.Error()
}
