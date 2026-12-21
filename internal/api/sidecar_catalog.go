package api

import "github.com/BSVanon/Anvil/internal/sidecar"

// Priced side-cars are handler-priced routes (chargeSidecar, sidecar_paid.go):
// the gate charges the entry's price, not a route price of its own, so
// /.well-known/x402 lists each priced side-car from its entry, one row per
// method, at the path /svc/<name>/... (every path below the name costs the
// same). A pricing=sidecar entry is listed at its max_price_sats, marked
// price_varies and price_is_maximum: the side-car names each request's
// price, never above that ceiling. price_is_maximum is the one field this
// adds to the entry shape, beside price_is_minimum.
//
// A side-car is listed only where its route can take the payment (a payment
// gate with a payee, BRC-31 for an auth=brc31 entry, BRC-105 for a
// pricing=sidecar one), since otherwise it answers 503, and only when its
// entry is advertised: an unadvertised side-car's name is not published here.

const (
	sidecarDefaultDescription = "Operator side-car service"
	sidecarFixedNote          = "handler-priced: every path below /svc/<name>/ costs the listed price"
	sidecarDynamicNote        = "side-car-priced: the listed price is the most a request costs; the side-car prices each request and the node's 402 names that price"
)

type advertisedSidecarPayment struct {
	entry   sidecar.Entry
	price   int64
	methods sidecarPaymentMethods
}

func (s *Server) advertisedSidecarPayments() []advertisedSidecarPayment {
	pg := s.paymentGate
	if s.sidecars == nil || pg == nil || pg.payeeScriptHex == "" || !s.publicationPolicy.PublicPeerView().PublishTopology {
		return nil
	}
	var out []advertisedSidecarPayment
	for _, entry := range s.sidecars.List() {
		brc31 := entry.Auth == "brc31"
		if !entry.Advertise || (brc31 && s.sidecarBRC31 == nil) {
			continue
		}
		price := sidecarListingPrice(entry)
		methods := pg.sidecarPaymentCapabilities(price, brc31, entry.Pricing == sidecar.PricingSidecar)
		if methods != 0 {
			out = append(out, advertisedSidecarPayment{entry, price, methods})
		}
	}
	return out
}

func (s *Server) sidecarPaidEndpoints() []map[string]interface{} {
	var out []map[string]interface{}
	for _, paid := range s.advertisedSidecarPayments() {
		if _, offers := s.paymentGate.sidecarPaymentReadiness(paid.methods); offers == 0 {
			continue
		}
		entry := paid.entry
		description := entry.Description
		if description == "" {
			description = sidecarDefaultDescription
		}
		for _, method := range sidecarMethods(entry) {
			listed := map[string]interface{}{
				"method": method, "path": "/svc/" + entry.Name + "/...", "price": paid.price,
				"description": description, "note": sidecarFixedNote,
			}
			if entry.Pricing == sidecar.PricingSidecar {
				listed["price_varies"], listed["price_is_maximum"], listed["note"] = true, true, sidecarDynamicNote
			}
			out = append(out, listed)
		}
	}
	return out
}
