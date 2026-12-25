package api

import (
	"context"
	"net/http"
	"slices"

	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/BSVanon/Anvil/internal/sidecar"
)

// Side-car requests for auth=brc31 entries run on the BRC-31 sub-mux behind
// the same auth middleware and session manager as every BRC-31 route: the
// node verifies the caller and signs the response. serveSidecar
// (sidecar_routes.go) sends them here only for a configured name, so an
// unknown name keeps the main mux's 404 for a BRC-31 request too: no /svc/
// path is mounted on the main mux.

// sidecarBRC31Patterns are the sub-mux patterns, one per method an entry may
// allow. The BRC-31 body table (brc31_body_bound.go) lists each one.
var sidecarBRC31Patterns = []string{"GET /svc/", "POST /svc/", "PUT /svc/", "PATCH /svc/", "DELETE /svc/"}

// sidecarBRC31Body is the table's cap for those patterns, used only if a
// request reaches them without its entry: sidecarBRC31BodyRoute caps each
// request at its entry's max_body_bytes. A side-car body is opaque bytes, so
// it takes no JSON slot.
var sidecarBRC31Body = brc31BodyRoute{route: routeguard.Route{
	MaxBody: maxBRC31DefaultBody, Expansion: brc31BodyExpansion, ReadTimeout: routeguard.JSONReadTimeout,
}}

type sidecarEntryKey struct{}

// withSidecarEntry carries the entry serveSidecar matched through the BRC-31
// chain, so every step reads the same entry. Clients cannot set it.
func withSidecarEntry(r *http.Request, entry sidecar.Entry) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), sidecarEntryKey{}, entry))
}

func sidecarEntryOf(r *http.Request) (sidecar.Entry, bool) {
	entry, ok := r.Context().Value(sidecarEntryKey{}).(sidecar.Entry)
	return entry, ok
}

// registerSidecarBRC31 mounts the side-car patterns on sub and builds the
// chain serveSidecar uses: CORS, rate limit, the BRC-31 body bound, authMW,
// and the target and method checks before mux dispatch. It leaves out the
// private-home certificate status buffer, which holds whole responses and
// applies only to POST /messages/home.
func (s *Server) registerSidecarBRC31(sub *http.ServeMux, authMW brc31AuthFactory) {
	for _, pattern := range sidecarBRC31Patterns {
		s.registerBRC31Route(sub, pattern, http.HandlerFunc(s.handleSidecarBRC31))
	}
	// The unwrap runs after signature verification over the wire bytes
	// (BRC-118 §6.1) and the method and target checks, for every entry on
	// this chain: recognition reads the side-car rows, never the price.
	authed := brc31FixedAuthFailure(authMW, s.brc31Sessions.markVerified(sidecarBRC31Target(s.unwrapBRC105Multipart(sub))))
	s.sidecarBRC31 = brc31CORS(messageboxRateLimit(s.messageboxLimiter, s.boundBRC31Body(sub, authed)))
}

// sidecarBRC31Target writes signed refusals for a disallowed method (405)
// or an invalid target (400), including paths the sub-mux would redirect.
func sidecarBRC31Target(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entry, ok := sidecarEntryOf(r)
		if !ok {
			http.NotFound(w, r)
			return
		}
		if !slices.Contains(entry.Methods, r.Method) {
			writeSidecarMethodNotAllowed(w, entry)
			return
		}
		if escaped := r.URL.EscapedPath(); !sidecar.ValidTarget(r.URL) || serveMuxCleanPath(escaped) != escaped {
			writeSidecarFailure(w, r, sidecar.BadPath())
			return
		}
		next.ServeHTTP(w, r)
	})
}

// sidecarBRC31BodyRoute is boundBRC31Body's per-request hook for side-cars,
// beside relayRouteBound and channelBRC31BodyRoute: a side-car request is
// capped at its entry's max_body_bytes, with the longer read time of the
// transaction routes once that is above the JSON routes' cap.
func (s *Server) sidecarBRC31BodyRoute(r *http.Request, spec brc31BodyRoute) brc31BodyRoute {
	entry, ok := sidecarEntryOf(r)
	if !ok {
		return spec
	}
	spec = sidecarBRC31Body
	spec.route.MaxBody = entry.MaxBodyBytes
	if entry.MaxBodyBytes > routeguard.MaxJSONBody {
		spec.route.ReadTimeout = routeguard.BEEFReadTimeout
	}
	return spec
}

// takesFormPayment is false for a side-car entry that takes no BRC-105
// payment (free, or no BRC-105 rail): its forms keep the entry's own
// max_body_bytes with no prefix read, as before side-cars took forms. Every
// other opted-in route's form gets the form cap.
func (s *Server) takesFormPayment(r *http.Request) bool {
	entry, ok := sidecarEntryOf(r)
	if !ok {
		return true
	}
	price := sidecarListingPrice(entry)
	return s.paymentGate.sidecarPaymentCapabilities(price, entry.Auth == "brc31", entry.Pricing == sidecar.PricingSidecar)&sidecarBRC105 != 0
}

// handleSidecarBRC31 is the sub-mux handler: the caller is verified (or the
// request carries no BRC-31 headers) and the body is bounded.
func (s *Server) handleSidecarBRC31(w http.ResponseWriter, r *http.Request) {
	entry, ok := sidecarEntryOf(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	s.serveSidecarEntry(w, r, entry)
}
