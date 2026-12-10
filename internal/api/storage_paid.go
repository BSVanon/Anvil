package api

import (
	"net/http"

	"github.com/bsv-blockchain/go-bsv-middleware/pkg/middleware"
)

// Customer uploads and renewals are paid. The handler prices each request
// from its size and retention, exactly as POST /quote does
// (storage.RatePricer: storage.price_per_gb_month_sats, never under the
// advert's fee floor), and only then runs the node's payment gate at that
// price (withRoutePrice). The gate takes BRC-105, which the stock storage
// uploader pays, x402 and BRC-121 as on every other priced route. A payment
// buys one attempt: nothing is refunded when the attempt fails after it.
//
// The operator (operatorAuthorized) is never charged. A price of 0 is the
// operator's subsidy: a customer authenticated by BRC-31 is served free and
// the node pays the advert.

// codeStoragePaymentUnavailable answers a priced upload or renewal the node
// cannot take payment for: no payment gate (no payee) or a price beyond what
// the gate can carry. Nothing is reserved or spent.
const codeStoragePaymentUnavailable = "ERR_STORAGE_PAYMENT_UNAVAILABLE"

// chargeStorage serves r through serve once the price is settled: free for
// the operator and at a price of 0, otherwise after the payment gate admits a
// payment that covers price. serve gets the amount charged.
func (s *Server) chargeStorage(w http.ResponseWriter, r *http.Request, price int64, serve func(http.ResponseWriter, *http.Request, int64)) {
	if s.operatorAuthorized(r) {
		serve(w, r, 0)
		return
	}
	if identity, err := middleware.ShouldGetAuthenticatedIdentity(r.Context()); err != nil || identity == nil {
		writeCodedError(w, http.StatusUnauthorized, "ERR_BRC31_REQUIRED", "This route requires BRC-31 authentication.")
		return
	}
	if price == 0 {
		serve(w, r, 0)
		return
	}
	pg := s.paymentGate
	sats := int(price)
	if pg == nil || price < 0 || int64(sats) != price {
		writeCodedError(w, http.StatusServiceUnavailable, codeStoragePaymentUnavailable, "Storage payment is unavailable on this node.")
		return
	}
	priced := withRoutePrice(r, sats)
	if node := pg.nodePayee(priced); node == nil || node.AmountSats != sats {
		writeCodedError(w, http.StatusServiceUnavailable, codeStoragePaymentUnavailable, "Storage payment is unavailable on this node.")
		return
	}
	pg.Middleware(func(paidW http.ResponseWriter, paidR *http.Request) {
		if !nodePriceCovered(paidR) {
			writeCodedError(paidW, http.StatusPaymentRequired, codePaymentRequired, "The payment does not cover the storage price.")
			return
		}
		if s.beforeStorageCharge != nil {
			s.beforeStorageCharge()
		}
		serve(paidW, paidR, price)
	})(w, priced)
}
