package api

import (
	"crypto/sha256"
	"net/http"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
)

// A matching retry can receive 409 while the original is tracked and its reply
// window and prefix are live. If all 4,096 slots are occupied when the original
// settles, or if its window or prefix expires, the usual checks apply. On /renew
// those checks can return 503 ERR_STORAGE_BUSY while the original holds the lock.
const paidResultInFlightMax = 4096

type paidResultInFlight struct {
	binding        paidResultBinding
	rawQueryDigest [sha256.Size]byte
	prefix         string
	prefixes       *brc105PrefixStore
	deadline       time.Time
}

func (req *paidResultRequest) consumeBRC105(gate *brc105Gate, name string, payment *brc105PaymentEnvelope, txid string, tx *transaction.Transaction) error {
	if req == nil || req.method != paymentMethodBRC105 {
		return gate.recovery.consume(name)
	}
	key := paidResultCredentialKey(req.method, txid, tx, []string{payment.DerivationPrefix, payment.DerivationSuffix})
	s := req.store
	// Order the replay lookup with consumption, so a lookup can see the
	// in-flight entry as soon as the recovery record is taken out of circulation.
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := gate.recovery.consume(name); err != nil {
		return err
	}
	if len(s.inFlight) >= paidResultInFlightMax {
		return nil
	}
	if s.inFlight == nil {
		s.inFlight = make(map[string]*paidResultInFlight)
	}
	entry := &paidResultInFlight{
		binding: req.binding, rawQueryDigest: req.rawQueryDigest,
		prefix: payment.DerivationPrefix, prefixes: gate.prefixes,
		deadline: s.now().Add(req.window),
	}
	s.inFlight[key] = entry
	clear := func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.inFlight[key] == entry {
			delete(s.inFlight, key)
		}
	}
	timer := time.AfterFunc(req.window, clear)
	req.releaseInFlight = func() {
		timer.Stop()
		clear()
	}
	return nil
}

func (req *paidResultRequest) finishInFlight() {
	if req != nil && req.releaseInFlight != nil {
		req.releaseInFlight()
		req.releaseInFlight = nil
	}
}

func (s *paidResultStore) findOrInFlight(key, txid string, binding paidResultBinding, rawQueryDigest [sha256.Size]byte) (paidResult, bool, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	result, found := s.findLocked(key, txid, binding)
	entry := s.inFlight[key]
	if found || result.TxID != "" || entry == nil || !s.now().Before(entry.deadline) {
		return result, found, false
	}
	// The digest is stored by pointer for backwards compatibility on disk.
	want := entry.binding
	if want.ContentTypeDigest == nil || binding.ContentTypeDigest == nil || *want.ContentTypeDigest != *binding.ContentTypeDigest {
		return result, false, false
	}
	want.ContentTypeDigest, binding.ContentTypeDigest = nil, nil
	if want != binding || entry.rawQueryDigest != rawQueryDigest {
		return result, false, false
	}
	return result, false, entry.prefixes.liveUsedPrefix(entry.prefix, txid)
}

func (s *brc105PrefixStore) liveUsedPrefix(prefix, txid string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.entries[prefix]
	return !s.unavailable && s.file != nil && entry.used && entry.txid == txid && s.now().Before(entry.expires)
}

// The route's first lookup can race with settlement or the result write.
// Recheck only on the used-prefix path, using the route's replay admission.
func replayUsedBRC105Result(w http.ResponseWriter, r *http.Request) bool {
	req, _ := r.Context().Value(paidResultKey{}).(*paidResultRequest)
	return req != nil && req.method == paymentMethodBRC105 && req.replay(w, r, false)
}
