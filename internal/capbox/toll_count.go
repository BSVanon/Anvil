package capbox

// The toll binding count: the number of expiry-index keys, kept in step with
// every write that adds or deletes one (toll_sweep.go). When the index cannot
// be counted, the count is unknown: it reads as the cap, so new quotes answer
// the existing refusal, and the sweep retries the count each pass.

import (
	"github.com/syndtr/goleveldb/leveldb/util"
)

// reserveBinding takes one binding slot, or reports false at the cap or while
// the count is unknown.
func (s *Store) reserveBinding() bool {
	s.tolls.countMu.Lock()
	defer s.tolls.countMu.Unlock()
	if s.tolls.countUnknown || s.tolls.bindings >= s.opts.TollMaxBindings {
		return false
	}
	s.tolls.bindings++
	return true
}

func (s *Store) releaseBindings(n int) {
	s.tolls.countMu.Lock()
	if !s.tolls.countUnknown {
		s.tolls.bindings -= n
	}
	s.tolls.countMu.Unlock()
}

// countTollBindings reads the binding count from the expiry index.
func (s *Store) countTollBindings() error {
	if s.testCountError != nil {
		if err := s.testCountError(); err != nil {
			return err
		}
	}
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
	s.tolls.countUnknown = false
	s.tolls.countMu.Unlock()
	return nil
}

// markTollCountUnknown sets the count to the cap until a recount succeeds.
func (s *Store) markTollCountUnknown() {
	s.tolls.countMu.Lock()
	s.tolls.bindings = s.opts.TollMaxBindings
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
