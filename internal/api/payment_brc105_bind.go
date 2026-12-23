package api

import (
	"context"
	"net/http"
)

// brc105PriceBinding is a price bound to one BRC-105 challenge: the price a
// side-car named for one request (pricing=sidecar, sidecar_paid.go) and that
// request's scope. It is kept on the challenge's derivation prefix in the
// durable prefix store, written with the prefix's own issue record, so the
// binding is keyed exactly as the prefix is (and by the same payer identity)
// and lives as long as the prefix does. The zero value binds nothing: every
// other challenge, whose issue record is byte for byte what it was before.
//
// BRC-105 leaves the price to the server ("a static fee, dynamic, or zero",
// section 5.1) and has it check that the prefix is the one it advertised
// (section 6.4). The binding adds that the paid retry is charged the price
// the challenge named, and only for the request it was named for.
type brc105PriceBinding struct {
	price int64  // satoshis, above 0 when bound
	scope string // sidecarChallengeScope of the challenged request
}

const maxBRC105BindingScope = 64

func (b brc105PriceBinding) valid() bool {
	if b.price == 0 && b.scope == "" {
		return true
	}
	return b.price > 0 && b.scope != "" && len(b.scope) <= maxBRC105BindingScope
}

type brc105BindingKey struct{}

// withBRC105Binding returns r carrying a price binding for the BRC-105 offer
// the payment gate makes on it (addBRC105Offer). Like the other payment
// markers, it is a context value a client can neither set nor read.
func withBRC105Binding(r *http.Request, b brc105PriceBinding) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), brc105BindingKey{}, b))
}

// brc105BindingOf is r's price binding, the zero value when it has none.
func brc105BindingOf(r *http.Request) brc105PriceBinding {
	b, _ := r.Context().Value(brc105BindingKey{}).(brc105PriceBinding)
	return b
}

// brc105StoredAttempt is the recorded attempt a BRC-105 retry of r presents:
// prefix is held as used by txid, and txid's recovery record binds r and has
// not expired. serveBRC105 and the certificate step's recorded-attempt check
// (holdsSettledStoragePayment) share it.
func (pg *PaymentGate) brc105StoredAttempt(r *http.Request, prefix, txid string) (string, brc105RecoveryRecord, bool) {
	if !pg.brc105.prefixes.holdsTransaction(prefix, txid) {
		return "", brc105RecoveryRecord{}, false
	}
	name, record, ok := pg.brc105.recovery.lookup(txid)
	return name, record, ok && record.matchesRequest(r) && !record.expired(pg.brc105.recovery.now())
}

func (s *brc105PrefixStore) holdsTransaction(prefix, txid string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.entries[prefix]
	return entry.used && entry.txid == txid
}

func (s *brc105PrefixStore) challengeLive(prefix string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.now().Before(s.entries[prefix].expires)
}

// A recorded side-car prefix requires its original binding. Unbound and
// unknown prefixes keep their usual identity, expiry and replay checks.
func (s *brc105PrefixStore) matchesBinding(prefix string, binding brc105PriceBinding) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.entries[prefix].bound == binding
}

// boundPrice is the price prefix was issued with for scope. It answers for a
// prefix already claimed too: a recovery retry presents the prefix its first
// attempt claimed, and the gate decides whether that retry goes on
// (serveBRC105). An unknown prefix, one issued without a price, or one bound
// to another scope is bound to nothing.
func (s *brc105PrefixStore) boundPrice(prefix, scope string) (int64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[prefix]
	if !ok || scope == "" || entry.bound.price <= 0 || entry.bound.scope != scope {
		return 0, false
	}
	return entry.bound.price, true
}
