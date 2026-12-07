package api

import (
	"net/http"

	"github.com/BSVanon/Anvil/internal/relay"
)

// The owner relay's paid fallback runs through the payment gate's own dispatch
// (PaymentGate.Middleware), the same one every paid route uses, so each method
// the gate offers works here: x402 direct, BRC-105, BRC-121 and, when channels
// are on, a channel update. The relay keeps its own limits around the gate: the
// per-owner rate, the in-flight slots and the destination-host slot are taken
// before the gate runs, and the free allowance is never read or spent by a
// payment.

// relayCarriesPayment reports whether r names any payment method the gate
// dispatches on: a BRC-105 or direct X-Bsv-Payment value, BRC-121 headers, the
// removed X402-Proof header, or a channel update.
func relayCarriesPayment(r *http.Request) bool {
	return carriesOtherPayment(r) || carriesChannelHeaders(r)
}

// relayGateCanCharge reports whether the payment gate can take or offer the
// relay's price on this route: a gate that charges exactly the relay's price.
func (s *Server) relayGateCanCharge(r *http.Request, rel *relay.Relay) bool {
	pg := s.paymentGate
	if pg == nil {
		return false
	}
	node := pg.nodePayee(r)
	return node != nil && node.AmountSats == rel.PriceSats()
}

// serveRelayPayment settles the payment r carries through the gate, then
// forwards the relay. The destination-host slot is reserved first and kept only
// when the gate served the request (a payment accepted); any refusal releases
// it, so an invalid payment never spends the host's window.
func (s *Server) serveRelayPayment(w http.ResponseWriter, r *http.Request, rel *relay.Relay, req relay.Request) {
	pg := s.paymentGate
	if pg == nil {
		if isBRC105Payment(r.Header.Get(HeaderBSVPayment)) {
			writeCodedError(w, http.StatusBadRequest, "ERR_BRC105_UNAVAILABLE", "BRC-105 relay payment is unavailable.")
			return
		}
		writeCodedError(w, http.StatusServiceUnavailable, "ERR_RELAY_PAYMENT_UNAVAILABLE", "The relay payment price is unavailable.")
		return
	}
	if !s.relayGateCanCharge(r, rel) {
		writeCodedError(w, http.StatusServiceUnavailable, "ERR_RELAY_PAYMENT_UNAVAILABLE", "The relay payment price is unavailable.")
		return
	}
	releaseHost, code, wait, ok := rel.ReservePaid(req.Destination)
	if !ok {
		relaysRefused.Inc()
		relaysHostLimitRefused.Inc()
		w.Header().Set("Retry-After", retryAfterHeader(wait))
		writeCodedError(w, http.StatusTooManyRequests, code, "The relay destination is busy. Please retry later.")
		return
	}
	paid := false
	defer func() {
		if !paid {
			releaseHost()
		}
	}()
	pg.Middleware(func(paidW http.ResponseWriter, paidRequest *http.Request) {
		// The gate calls next only after a payment verified; a request it let
		// through unpaid is refused rather than relayed.
		if paidRequest.Context().Value(paidContextKey{}) != true {
			writeCodedError(paidW, http.StatusServiceUnavailable, "ERR_RELAY_PAYMENT_UNAVAILABLE", "The relay payment price is unavailable.")
			return
		}
		paid = true
		s.forwardRelay(paidW, paidRequest, rel, req)
	})(w, r)
}

// offerRelayPayment answers a spent free allowance with the gate's own 402
// offer, every method it offers, and reports whether it did. It reports false,
// leaving the caller's 429, when the gate cannot charge the relay's price.
func (s *Server) offerRelayPayment(w http.ResponseWriter, r *http.Request, rel *relay.Relay) bool {
	if !s.relayGateCanCharge(r, rel) {
		return false
	}
	s.paymentGate.Middleware(func(http.ResponseWriter, *http.Request) {
		// Without a payment header the gate only writes its offer; it never
		// serves, so nothing is relayed from here.
		writeCodedError(w, http.StatusServiceUnavailable, "ERR_RELAY_PAYMENT_UNAVAILABLE", "The relay payment price is unavailable.")
	})(w, r)
	return true
}
