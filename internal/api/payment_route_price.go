package api

import (
	"context"
	"net/http"
)

// routePriceKey marks a request whose handler priced it before running the
// payment gate: the node's price for this one request, in place of its
// route's listed price. The storage routes price each upload and renewal
// from its size and retention (storage_paid.go). Like the other payment
// markers, it is a context value a client can neither set nor read.
type routePriceKey struct{}

// withRoutePrice returns r priced at sats for the payment gate.
func withRoutePrice(r *http.Request, sats int) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), routePriceKey{}, sats))
}

// requestPrice is the node's price for r: the price its handler set
// (withRoutePrice), else its route's price (priceForPath). Every price the
// gate offers, checks or records for r comes from here, so a 402 challenge,
// the payment it accepts and the price it records always agree.
func (pg *PaymentGate) requestPrice(r *http.Request) int {
	if sats, ok := r.Context().Value(routePriceKey{}).(int); ok {
		return sats
	}
	return pg.priceForPath(r.URL.Path)
}
