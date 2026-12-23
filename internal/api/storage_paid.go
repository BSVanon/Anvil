package api

import (
	"context"
	"encoding/hex"
	"net/http"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/counters"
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
// The operator is never charged. A price of 0 is the
// operator's subsidy: an admitted customer is served free and the node
// pays the advert.

// codeStoragePaymentUnavailable answers a priced upload or renewal the node
// cannot take payment for: no payment gate (no payee) or a price beyond what
// the gate can carry. Nothing is reserved or spent.
const codeStoragePaymentUnavailable = "ERR_STORAGE_PAYMENT_UNAVAILABLE"

type brc105StorageStoreKey struct{}

var storageRefused = counters.Register(counters.Spec{
	Name: "storage_refused",
	Help: "storage uploads and renewals refused by storage.allow (operator only)",
})

// SetStorageAccess installs the startup policy for storage uploads and renewals.
func (s *Server) SetStorageAccess(mode string, identities []string) {
	s.storageAcl.set(mode, config.AllowOpen, identities)
}

func (s *Server) storageAllowMode() string {
	return s.storageAcl.p.Load().effectiveMode(config.AllowOpen)
}

// storageWriteCaller admits the operator or an authenticated customer. An
// empty caller denotes the operator, who can also renew another owner's file.
func (s *Server) storageWriteCaller(w http.ResponseWriter, r *http.Request) (string, bool) {
	if s.operatorTokenValid(r) {
		return "", true
	}
	identity, err := middleware.ShouldGetAuthenticatedIdentity(r.Context())
	if err != nil || identity == nil {
		writeCodedError(w, http.StatusUnauthorized, "ERR_BRC31_REQUIRED", "This route requires BRC-31 authentication.")
		return "", false
	}
	owner := hex.EncodeToString(identity.Compressed())
	allowed, operator := s.storageAcl.p.Load().admission(owner, s.admin, config.AllowOpen)
	if operator {
		return "", true
	}
	if !allowed {
		storageRefused.Inc()
		writeCodedError(w, http.StatusForbidden, "ERR_STORAGE_NOT_ALLOWED", "This node does not offer storage to this identity.")
		return "", false
	}
	return owner, true
}

// chargeStorage checks admission at charging time on the open-mode path.
func (s *Server) chargeStorage(w http.ResponseWriter, r *http.Request, price int64, serve func(http.ResponseWriter, *http.Request, int64)) {
	owner, ok := s.storageWriteCaller(w, r)
	if !ok {
		return
	}
	s.chargeAdmittedStorage(w, r, owner, price, serve)
}

// chargeAdmittedStorage settles the price using the caller's admission
// decision. An empty owner means the operator is served free.
func (s *Server) chargeAdmittedStorage(w http.ResponseWriter, r *http.Request, owner string, price int64, serve func(http.ResponseWriter, *http.Request, int64)) {
	if owner != "" {
		// [certgate.payments]: decided once here, at this price; the payment
		// step below sees the decision on r and does not decide again.
		var admitted bool
		if r, admitted = s.paymentCertificates.admitStorage(w, r, price); !admitted {
			return
		}
	}
	if owner == "" || price == 0 {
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
	priced = priced.WithContext(context.WithValue(priced.Context(), brc105StorageStoreKey{}, s.storageStore()))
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
