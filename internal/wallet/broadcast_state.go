package wallet

import (
	"sync"

	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

const (
	walletAcceptedTxIDCapacity  = 4096
	walletAmbiguousLogCapacity  = 4096
	walletRefusalDetailCapacity = 4096
)

type boundedTxIDSet struct {
	capacity int
	entries  map[string]struct{}
	order    []string
}

func newBoundedTxIDSet(capacity int) *boundedTxIDSet {
	return &boundedTxIDSet{capacity: capacity, entries: make(map[string]struct{})}
}

func (s *boundedTxIDSet) add(txid string) bool {
	if s.capacity <= 0 {
		return false
	}
	if _, ok := s.entries[txid]; ok {
		return false
	}
	if len(s.order) == s.capacity {
		delete(s.entries, s.order[0])
		copy(s.order, s.order[1:])
		s.order = s.order[:len(s.order)-1]
	}
	s.entries[txid] = struct{}{}
	s.order = append(s.order, txid)
	return true
}

func (s *boundedTxIDSet) contains(txid string) bool {
	_, ok := s.entries[txid]
	return ok
}

type boundedTxIDDetails struct {
	capacity int
	entries  map[string]string
	order    []string
}

func newBoundedTxIDDetails(capacity int) *boundedTxIDDetails {
	return &boundedTxIDDetails{capacity: capacity, entries: make(map[string]string)}
}

func (d *boundedTxIDDetails) put(txid, detail string) {
	if d.capacity <= 0 {
		return
	}
	if _, ok := d.entries[txid]; !ok {
		if len(d.order) == d.capacity {
			delete(d.entries, d.order[0])
			copy(d.order, d.order[1:])
			d.order = d.order[:len(d.order)-1]
		}
		d.order = append(d.order, txid)
	}
	d.entries[txid] = boundedWalletAnswer(detail)
}

func (d *boundedTxIDDetails) get(txid string) string { return d.entries[txid] }
func (d *boundedTxIDDetails) delete(txid string) {
	delete(d.entries, txid)
	for i := 0; i < len(d.order); {
		if d.order[i] != txid {
			i++
			continue
		}
		copy(d.order[i:], d.order[i+1:])
		d.order = d.order[:len(d.order)-1]
	}
}

type walletBroadcastCall struct {
	done   chan struct{}
	result wdk.PostedTxID
}

type walletBroadcastCoordinator struct {
	mu              sync.Mutex
	inFlight        map[string]*walletBroadcastCall
	accepted        *boundedTxIDSet
	ambiguousLogged *boundedTxIDSet
	refusals        *boundedTxIDDetails
}

func newWalletBroadcastCoordinator() *walletBroadcastCoordinator {
	return &walletBroadcastCoordinator{
		inFlight:        make(map[string]*walletBroadcastCall),
		accepted:        newBoundedTxIDSet(walletAcceptedTxIDCapacity),
		ambiguousLogged: newBoundedTxIDSet(walletAmbiguousLogCapacity),
		refusals:        newBoundedTxIDDetails(walletRefusalDetailCapacity),
	}
}

func (c *walletBroadcastCoordinator) recordBoundAccepted(txid string, answer *txrelay.BroadcastResult) {
	if !walletBroadcastAccepted(txid, answer) {
		return
	}
	c.recordAccepted(txid)
}

func (c *walletBroadcastCoordinator) recordAccepted(txid string) {
	c.mu.Lock()
	c.accepted.add(txid)
	c.refusals.delete(txid)
	c.mu.Unlock()
}

func (c *walletBroadcastCoordinator) do(txid string, post func() wdk.PostedTxID) wdk.PostedTxID {
	return c.run(txid, post, true)
}

// doFresh runs post even when txid's acceptance is already recorded, and
// returns post's own answer: a recorded acceptance neither skips the walk
// nor replaces a refusal. It still joins a post already in flight for txid,
// and a success is recorded as do records it. Only the reconciler's daily
// sweep re-post uses it.
func (c *walletBroadcastCoordinator) doFresh(txid string, post func() wdk.PostedTxID) wdk.PostedTxID {
	return c.run(txid, post, false)
}

func (c *walletBroadcastCoordinator) run(txid string, post func() wdk.PostedTxID, sticky bool) (result wdk.PostedTxID) {
	c.mu.Lock()
	if sticky && c.accepted.contains(txid) {
		c.mu.Unlock()
		return walletAcceptedResult(txid)
	}
	if call := c.inFlight[txid]; call != nil {
		c.mu.Unlock()
		<-call.done
		return call.result
	}
	call := &walletBroadcastCall{done: make(chan struct{})}
	c.inFlight[txid] = call
	c.mu.Unlock()

	postReturned := false
	defer func() {
		c.mu.Lock()
		if !postReturned {
			if sticky && c.accepted.contains(txid) {
				result = walletAcceptedResult(txid)
			} else {
				result = walletAmbiguousResult(txid, "wallet broadcast did not complete")
			}
		} else if result.TxID == "" {
			result = walletAmbiguousResult(txid, "wallet broadcast returned no result")
		} else if result.Result == wdk.PostedTxIDResultSuccess {
			if result.TxID == txid {
				c.accepted.add(txid)
				c.refusals.delete(txid)
			} else {
				result = walletAmbiguousResult(txid, "wallet broadcast returned success for another transaction")
			}
		} else if c.accepted.contains(txid) {
			if sticky {
				result = walletAcceptedResult(txid)
			}
		} else if result.Error == nil {
			c.refusals.put(txid, result.Data)
		}
		call.result = result
		if c.inFlight[txid] == call {
			delete(c.inFlight, txid)
		}
		close(call.done)
		c.mu.Unlock()
	}()

	result = post()
	postReturned = true
	return result
}

func (c *walletBroadcastCoordinator) markAmbiguousLogged(txid string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ambiguousLogged.add(txid)
}

func (c *walletBroadcastCoordinator) refusalDetail(txid string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.refusals.get(txid)
}

func walletAcceptedResult(txid string) wdk.PostedTxID {
	return wdk.PostedTxID{Result: wdk.PostedTxIDResultSuccess, TxID: txid}
}
