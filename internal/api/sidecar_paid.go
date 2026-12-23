package api

import (
	"encoding/hex"
	"net/http"

	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/bsv-blockchain/go-bsv-middleware/pkg/middleware"
)

// A side-car's price is settled as storage's is (storage_paid.go): the node
// prices the request, then runs its payment gate at that price
// (withRoutePrice), so the gate offers, checks and records that price and no
// other. Fixed prices take BRC-105, BRC-121 and direct payments. The forwarded
// Caller mirrors the canonical BRC-105 server middleware: req.auth.identityKey
// and req.payment {satoshisPaid, accepted, tx}, with the txid in place of the
// raw transaction. A payment buys one attempt: nothing is refunded when the
// side-car fails after it. The node never spends from its wallet for a
// side-car.
//
// Side-cars must be idempotent on the forwarded txid. A paid request whose
// BRC-105 insertion was uncertain answers 503 without forwarding, and the
// client's retry of the same transaction is served by the existing recovery
// path (serveBRC105), which forwards it then, with that same txid. The gate
// forwards one accepted payment once, but a side-car that keys its work by
// txid stays correct if an answer is lost after the work was done.
//
// auth=none routes have no BRC-31 identity, and the gate still takes BRC-121
// (takesBRC121, brc121.go) and direct X-Bsv-Payment there. BRC-105 needs the identity
// (serveBRC105). Such a route is forwarded with IdentityKey "unknown".

// codeSidecarPaymentUnavailable answers a priced side-car request the node
// cannot take payment for: no payment gate (no payee), a price the gate
// cannot carry, or, for pricing=sidecar, no BRC-105 to bind the price to.
const codeSidecarPaymentUnavailable = "ERR_SIDECAR_PAYMENT_UNAVAILABLE"

func writeSidecarPaymentUnavailable(w http.ResponseWriter) {
	writeCodedError(w, http.StatusServiceUnavailable, codeSidecarPaymentUnavailable, "Sidecar payment is unavailable on this node.")
}

// serveSidecarEntry admits a request before dispatching or asking the payment
// gate to charge. Request concurrency stays reserved through the gate and
// the forward. Active stream slots are acquired at forwarding time.
func (s *Server) serveSidecarEntry(w http.ResponseWriter, r *http.Request, entry sidecar.Entry) {
	if (entry.WebSocket || len(entry.ResponseHeaders) != 0) && s.publicURL != "" {
		r = sidecar.WithPublicURL(r, s.publicURL)
	}
	if s.contentServer.ServeMode() == content.ServeScoped {
		r = sidecar.WithNeutralUpstreamFailures(r)
	}
	if !sidecar.ValidTarget(r.URL) {
		writeSidecarFailure(w, r, sidecar.BadPath())
		return
	}
	if s.limitSidecarClient(w, r, entry) {
		return
	}
	if s.serveSidecarUpgrade(w, r, entry) {
		return
	}
	operator := s.operatorAuthorized(r)
	identity, ok := sidecarIdentity(r, entry)
	if operator {
		identity = s.sidecarOperatorIdentity(r, entry)
	} else if !ok {
		writeCodedError(w, http.StatusUnauthorized, "ERR_BRC31_REQUIRED", "This route requires BRC-31 authentication.")
		return
	}
	if entry.Auth == "brc31" && ok && entry.Stream == sidecar.StreamResponse {
		r = sidecar.WithBufferedResponse(r)
	}
	caller := sidecar.Caller{IdentityKey: identity}
	dynamic := entry.Pricing == sidecar.PricingSidecar
	free := !dynamic && entry.PriceSats == 0
	method := sidecarPaymentMethod(r)
	if operator || (free && (method == 0 || s.paymentGate == nil)) {
		if failure := s.sidecars.Forward(w, r, entry, caller); failure != nil {
			writeSidecarFailure(w, r, failure)
		}
		return
	}

	res, failure := s.sidecars.ReservePayment(r, entry)
	if failure != nil {
		writeSidecarFailure(w, r, failure)
		return
	}
	defer res.Release()
	bodyHash, failure := res.BufferBody(w, r)
	if failure != nil {
		writeSidecarFailure(w, r, failure)
		return
	}
	scope := bindSidecarRequest(r, entry, identity, bodyHash)
	r = withSidecarPaymentRequest(withSidecarEntry(r, entry), scope)
	pg := s.paymentGate
	retry := pg.sidecarRetry(r, method)
	if retry.found {
		if retry.price == 0 {
			writeSidecarUnmatchedPayment(w)
			return
		}
		authenticated := entry.Auth == "brc31"
		if pg.sidecarPaymentCapabilities(retry.price, authenticated, false)&method == 0 {
			writeSidecarPaymentUnavailable(w)
			return
		}
		if method == sidecarBRC105 {
			r = withBRC105Binding(r, brc105PriceBinding{price: retry.price, scope: retry.scope})
		}
		s.chargeSidecar(w, r, res, caller, retry.price)
		return
	}
	if free {
		if failure := res.Forward(w, r, caller); failure != nil {
			writeSidecarFailure(w, r, failure)
		}
		return
	}

	price := sidecarListingPrice(entry)
	capabilities := pg.sidecarPaymentCapabilities(price, entry.Auth == "brc31", dynamic)
	ready, offers := pg.sidecarPaymentReadiness(capabilities)
	if ready == 0 || (method == 0 && offers == 0) {
		writeSidecarPaymentUnavailable(w)
		return
	}
	scope.offers = offers
	r = withSidecarPaymentRequest(r, scope)
	challengeScope := scope.challengeScope()
	if dynamic && !relayCarriesPayment(r) {
		price, failure = res.Quote(w, r, caller)
		if failure != nil {
			writeSidecarFailure(w, r, failure)
			return
		}
		if price == 0 {
			return
		}
		// Issuing a quote may take time. Check again before minting a prefix.
		_, scope.offers = pg.sidecarPaymentReadiness(capabilities)
		r = withSidecarPaymentRequest(r, scope)
	} else if method == sidecarBRC105 && ready&method != 0 {
		var bound bool
		price, bound = sidecarBoundPrice(pg, r, price, challengeScope)
		if !bound {
			writeSidecarUnmatchedPayment(w)
			return
		}
	} else if dynamic && method != sidecarBRC105 {
		writeSidecarUnmatchedPayment(w)
		return
	}
	if method != 0 && ready&method == 0 {
		writeSidecarPaymentUnavailable(w)
		return
	}
	r = withBRC105Binding(r, brc105PriceBinding{price: price, scope: challengeScope})
	s.chargeSidecar(w, r, res, caller, price)
}

func writeSidecarUnmatchedPayment(w http.ResponseWriter) {
	writeCodedError(w, http.StatusPaymentRequired, codePaymentRequired, "The payment does not match a price this node bound for this sidecar request.")
}

// chargeSidecar uses the gate's verified amount. The side-car is node-priced,
// so every satoshi in the verified receipt was paid to the node.
func (s *Server) chargeSidecar(w http.ResponseWriter, r *http.Request, res *sidecar.Reservation, caller sidecar.Caller, price int64) {
	s.paymentGate.Middleware(func(paidW http.ResponseWriter, paidR *http.Request) {
		p, _ := paidR.Context().Value(verifiedPaymentKey{}).(*verifiedPayment)
		if p == nil || p.txid == "" || !nodePriceCovered(paidR) {
			writeCodedError(paidW, http.StatusPaymentRequired, codePaymentRequired, "The payment does not cover the sidecar price.")
			return
		}
		caller.SatoshisPaid, caller.Accepted, caller.Txid = int64(p.paidSats), true, p.txid
		if failure := res.Forward(paidW, paidR, caller); failure != nil {
			writeSidecarFailure(paidW, paidR, failure)
		}
	})(w, withRoutePrice(r, int(price)))
}

// sidecarBoundPrice looks up an unaccepted payment's quote on the current
// service generation. An already accepted payment uses its recovery record.
func sidecarBoundPrice(pg *PaymentGate, r *http.Request, max int64, scope string) (int64, bool) {
	if carriesChannelHeaders(r) {
		return 0, false
	}
	payment, err := parseBRC105Payment(r.Header.Get(HeaderBSVPayment))
	if err != nil {
		return 0, false
	}
	price, ok := pg.brc105.prefixes.boundPrice(payment.DerivationPrefix, scope)
	return price, ok && price <= max
}

// sidecarIdentity is the identity forwarded for a caller who is not the
// operator: the verified BRC-31 identity (compressed hex) on an auth=brc31
// entry, false without one; "unknown" on an auth=none entry.
func sidecarIdentity(r *http.Request, entry sidecar.Entry) (string, bool) {
	if entry.Auth != "brc31" {
		return "unknown", true
	}
	identity, err := middleware.ShouldGetAuthenticatedIdentity(r.Context())
	if err != nil || identity == nil {
		return "", false
	}
	return hex.EncodeToString(identity.Compressed()), true
}

// sidecarOperatorIdentity is the operator's forwarded identity: the verified
// BRC-31 identity on an auth=brc31 entry, or, for the operator token without
// one, the node's own identity, as the messagebox maps that token
// (resolveMessageCaller). An auth=none entry forwards "unknown".
func (s *Server) sidecarOperatorIdentity(r *http.Request, entry sidecar.Entry) string {
	if identity, ok := sidecarIdentity(r, entry); ok {
		return identity
	}
	if s.identityPub != "" {
		return s.identityPub
	}
	return "unknown"
}
