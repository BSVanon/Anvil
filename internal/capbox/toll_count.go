package capbox

// The toll binding count: the number of expiry-index keys, kept in step with
// every write that adds or deletes one (toll_sweep.go), and the same count
// per queue owner, which caps one owner's share of the node-wide bound. When the index cannot
// be counted, the count is unknown: it reads as the cap, so new quotes answer
// the existing refusal, and the sweep retries the count each pass.

import (
	"encoding/json"

	"github.com/syndtr/goleveldb/leveldb/util"
)

// reserveBinding takes one binding slot for owner, or reports false at the
// node-wide cap, at the owner's share of it, or while the count is unknown.
// Both counts are checked and raised under one lock, so two quotes cannot
// both pass either limit.
func (s *Store) reserveBinding(owner string) bool {
	s.tolls.countMu.Lock()
	defer s.tolls.countMu.Unlock()
	if s.tolls.countUnknown || s.tolls.bindings >= s.opts.TollMaxBindings ||
		s.tolls.owners[owner] >= s.opts.TollMaxBindingsPerOwner {
		return false
	}
	s.tolls.bindings++
	s.tolls.owners[owner]++
	return true
}

// releaseBindings takes freed bindings off the node count and off each
// owner's count.
func (s *Store) releaseBindings(freed map[string]int) {
	s.tolls.countMu.Lock()
	defer s.tolls.countMu.Unlock()
	if s.tolls.countUnknown {
		return
	}
	for owner, n := range freed {
		s.tolls.bindings -= n
		if left := s.tolls.owners[owner] - n; left > 0 {
			s.tolls.owners[owner] = left
		} else {
			delete(s.tolls.owners, owner)
		}
	}
}

// bindingOwner is the queue owner a binding counts against. A binding
// carries its owner; one written by an earlier release has none, and takes
// the owner of its queue, or the empty owner when that record is gone.
func (s *Store) bindingOwner(queue, quote string) string {
	if raw, err := s.db.Get(tollQuoteKey(queue, quote), nil); err == nil {
		var binding tollQuoteRecord
		if json.Unmarshal(raw, &binding) == nil && binding.Owner != "" {
			return binding.Owner
		}
	}
	if raw, err := s.db.Get(boxKey(queue), nil); err == nil {
		var rec record
		if json.Unmarshal(raw, &rec) == nil {
			return rec.Owner
		}
	}
	return ""
}

// countTollBindings reads the binding counts from the expiry index.
func (s *Store) countTollBindings() error {
	if s.testCountError != nil {
		if err := s.testCountError(); err != nil {
			return err
		}
	}
	iter := s.db.NewIterator(util.BytesPrefix([]byte(prefixTollExpiry)), nil)
	defer iter.Release()
	n := 0
	owners := map[string]int{}
	for iter.Next() {
		n++
		if queue, quote, ok := splitTollExpiryKey(iter.Key()); ok {
			owners[s.bindingOwner(queue, quote)]++
		} else {
			owners[""]++
		}
	}
	if err := iter.Error(); err != nil {
		return err
	}
	s.tolls.countMu.Lock()
	s.tolls.bindings = n
	s.tolls.owners = owners
	s.tolls.countUnknown = false
	s.tolls.countMu.Unlock()
	return nil
}

// markTollCountUnknown sets the count to the cap until a recount succeeds.
func (s *Store) markTollCountUnknown() {
	s.tolls.countMu.Lock()
	s.tolls.bindings = s.opts.TollMaxBindings
	s.tolls.owners = map[string]int{}
	s.tolls.countUnknown = true
	s.tolls.countMu.Unlock()
}

func (s *Store) tollCountUnknown() bool {
	s.tolls.countMu.Lock()
	defer s.tolls.countMu.Unlock()
	return s.tolls.countUnknown
}

// recountTollBindings retries the count, serialized with binding deletes so
// no delete lands between the read and the replaced value.
func (s *Store) recountTollBindings() error {
	s.bindMu.Lock()
	defer s.bindMu.Unlock()
	return s.countTollBindings()
}

// tollBindingCount is the exact number of stored bindings.
func (s *Store) tollBindingCount() int {
	s.tolls.countMu.Lock()
	defer s.tolls.countMu.Unlock()
	return s.tolls.bindings
}
