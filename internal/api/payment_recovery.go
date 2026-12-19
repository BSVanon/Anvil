package api

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash"
	"net/http"
	"sync"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
)

// The recovery set reserves room before a submit and retains request bindings
// for retryable refusals. A capacity refusal retains only the binding and
// payees, since it provides no evidence of a submission.
const directPaymentRecoveryCapacity = directPaymentReplayCapacity + maxDirectPaymentSubmits

type directPaymentRecovery struct {
	binding    string
	payees     []Payee
	code       string
	message    string
	retryAfter time.Duration
	at         time.Time
}

type directPaymentRecoverySet struct {
	mu       sync.Mutex
	now      func() time.Time
	window   time.Duration
	capacity int
	entries  map[chainhash.Hash]directPaymentRecovery
}

func newDirectPaymentRecoverySet(window time.Duration, now func() time.Time) *directPaymentRecoverySet {
	return &directPaymentRecoverySet{
		now: now, window: window, capacity: directPaymentRecoveryCapacity,
		entries: make(map[chainhash.Hash]directPaymentRecovery),
	}
}

// lookup reads an unexpired recovery without reserving capacity. This lets a
// first use retain the original payee-validation order while a retry selects
// the payees recorded when the node first told its payer to retry.
func (s *directPaymentRecoverySet) lookup(txid chainhash.Hash, binding string) (refusal *paymentRefusal, recordedPayees []Payee, mismatch, found bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[txid]
	if !ok {
		return nil, nil, false, false
	}
	if s.now().Sub(entry.at) >= s.window {
		return nil, nil, false, false
	}
	if entry.binding != binding {
		return nil, nil, true, true
	}
	if entry.message != "" {
		refusal = &paymentRefusal{code: entry.code, msg: entry.message, retryAfter: entry.retryAfter}
	}
	return refusal, clonePayees(entry.payees), false, true
}

// begin reserves a bounded record. A non-nil refusal is the exact uncertain
// instruction previously returned for this transaction and request binding.
func (s *directPaymentRecoverySet) begin(txid chainhash.Hash, binding string, payees []Payee) (refusal *paymentRefusal, recordedPayees []Payee, mismatch, full bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if entry, ok := s.entries[txid]; ok {
		if now.Sub(entry.at) >= s.window {
			delete(s.entries, txid)
		} else if entry.binding != binding {
			return nil, nil, true, false
		} else if entry.message != "" {
			return &paymentRefusal{code: entry.code, msg: entry.message, retryAfter: entry.retryAfter}, clonePayees(entry.payees), false, false
		} else {
			return nil, clonePayees(entry.payees), false, false
		}
	}
	if !s.hasCapacityLocked(now) {
		return nil, nil, false, true
	}
	recordedPayees = clonePayees(payees)
	s.entries[txid] = directPaymentRecovery{binding: binding, payees: recordedPayees, at: now}
	return nil, clonePayees(recordedPayees), false, false
}

// keepCapacityBinding reports a binding mismatch. It leaves any prior
// submission refusal intact so a capacity refusal cannot change recovery.
func (s *directPaymentRecoverySet) keepCapacityBinding(txid chainhash.Hash, binding string, payees []Payee) (mismatch bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	entry, exists := s.entries[txid]
	if exists && now.Sub(entry.at) < s.window {
		if entry.binding != binding {
			return true
		}
		entry.at = now
		s.entries[txid] = entry
	} else if s.hasCapacityLocked(now) {
		s.entries[txid] = directPaymentRecovery{binding: binding, payees: clonePayees(payees), at: now}
	}
	return false
}

func (s *directPaymentRecoverySet) ready() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.entries) < s.capacity {
		return true
	}
	// A retry can have adopted an entry before it expired. Discovery must
	// leave that entry in place so the retry can refresh it on finish.
	now := s.now()
	live := 0
	for _, entry := range s.entries {
		if now.Sub(entry.at) < s.window {
			live++
		}
	}
	return live < s.capacity
}

func (s *directPaymentRecoverySet) hasCapacityLocked(now time.Time) bool {
	if len(s.entries) >= s.capacity {
		for id, entry := range s.entries {
			if now.Sub(entry.at) >= s.window {
				delete(s.entries, id)
			}
		}
	}
	return len(s.entries) < s.capacity
}

func clonePayees(payees []Payee) []Payee {
	return append([]Payee(nil), payees...)
}

// finish removes a reservation after a final answer and retains every
// retryable coded answer so the same request binding can try again.
func (s *directPaymentRecoverySet) finish(txid chainhash.Hash, answer *paymentRefusal) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[txid]
	if !ok {
		return
	}
	if answer == nil || answer.retryAfter <= 0 {
		delete(s.entries, txid)
		return
	}
	entry.code = answer.code
	entry.message = answer.msg
	entry.retryAfter = answer.retryAfter
	entry.at = s.now()
	s.entries[txid] = entry
}

func retryablePaymentRefusal(err error) *paymentRefusal {
	var refusal *paymentRefusal
	if errors.As(err, &refusal) && refusal.retryAfter > 0 {
		return refusal
	}
	return nil
}

// paymentRequestBinding binds recovery to immutable request fields. The payees
// checked on first use are stored separately, so a later price change cannot
// strand a payment that this node told its payer to retry.
func paymentRequestBinding(r *http.Request) string {
	if scope := sidecarRequestOf(r).binding; scope != "" {
		return scope
	}
	h := sha256.New()
	writePaymentBindingPart(h, r.Method)
	writePaymentBindingPart(h, r.Host)
	writePaymentBindingPart(h, r.URL.EscapedPath())
	writePaymentBindingPart(h, r.URL.RawQuery)
	return hex.EncodeToString(h.Sum(nil))
}

func writePaymentBindingPart(h hash.Hash, value string) {
	var size [8]byte
	binary.BigEndian.PutUint64(size[:], uint64(len(value)))
	_, _ = h.Write(size[:])
	_, _ = h.Write([]byte(value))
}
