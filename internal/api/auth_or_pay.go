package api

import (
	"net/http"

	"github.com/BSVanon/Anvil/internal/envelope"
)

func (s *Server) authOrPay(next http.HandlerFunc) http.HandlerFunc {
	h := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Expose-Headers", s.paidCORSExposedHeaders())
		// Handle CORS preflight for authOrPay endpoints
		if r.Method == http.MethodOptions {
			w.Header().Set("Access-Control-Allow-Headers", s.paidCORSAllowedHeaders())
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			w.WriteHeader(http.StatusNoContent)
			return
		}

		// Operator bearer token, constant-time — same helper isAuthed and
		// openRead use (auth.go).
		if s.isOperatorToken(r) || scopedCallScope(r) != "" {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			next(w, r)
			return
		}

		// If no valid auth token, try x402 payment
		if s.paymentGate != nil {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			s.paymentGate.Middleware(next)(w, r)
			return
		}

		// A gated route stays gated on a node that charges nothing.
		if s.paymentCertificates.refuse(w, r) {
			return
		}

		// Final fallback: a signed envelope proves key ownership, while the inscription
		// cost (real sats) is the natural spam filter. Ingest() will still
		// fully validate the envelope before accepting it.
		ticket, body, ok := readSignedEnvelopeBody(w, r)
		if !ok {
			return
		}
		defer ticket.Close()
		if len(body) > 0 {
			env, parseErr := envelope.UnmarshalEnvelope(body)
			if parseErr == nil && env.Signature != "" && env.Pubkey != "" {
				if valErr := env.Validate(); valErr == nil {
					// Valid signed envelope — replay body for handler
					replayRequestBody(r, body)
					w.Header().Set("Access-Control-Allow-Origin", "*")
					next(w, r)
					return
				}
			}
			// Signature check failed — replay body so error handler can read it
			replayRequestBody(r, body)
		}

		w.Header().Set("Access-Control-Allow-Origin", "*")
		writeError(w, http.StatusUnauthorized, "unauthorized — provide auth token, x402 payment, or signed envelope")
	}
	return s.optionalPaidBRC31(h)
}

// authOrPayBinary is authOrPay for endpoints whose request body is binary
// (e.g. /broadcast accepts raw BEEF). Differences from authOrPay:
//  1. No signed-envelope fallback — its credential read would corrupt a large BEEF body.
//  2. x402 delegation requires a positive price for the endpoint. A zero-
//     priced endpoint on a payment-gate-configured node would otherwise
//     pass through unauthenticated via resolvePayees' "no payees = free"
//     fall-through (payment_resolve.go). For binary write endpoints like
//     /broadcast this would be a high-severity auth bypass — callers could
//     relay arbitrary transactions without credentials.
//  3. When neither auth nor payment is configured on the node, returns 403
//     ("endpoint disabled") rather than 401 — consistent with the prior
//     requireAuth behavior and more accurate (server-side config issue, not
//     a caller credential issue).
func (s *Server) authOrPayBinary(next http.HandlerFunc) http.HandlerFunc {
	h := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Expose-Headers", s.paidCORSExposedHeaders())
		// CORS preflight
		if r.Method == http.MethodOptions {
			w.Header().Set("Access-Control-Allow-Headers", s.paidCORSAllowedHeaders())
			w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
			w.WriteHeader(http.StatusNoContent)
			return
		}

		// 1. Bearer token, constant-time — same helper isAuthed and openRead use.
		if s.isOperatorToken(r) || scopedCallScope(r) != "" {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			next(w, r)
			return
		}

		// [certgate.payments] lists this path: every other way in, priced or
		// not, needs the certificate decision first (an unauthenticated
		// caller gets ERR_BRC31_REQUIRED). An admitted caller may then use
		// the free tip update, which tipCredential left to this point.
		if s.paymentCertificates.gates(r) {
			var admitted bool
			if r, admitted = s.paymentCertificates.admit(w, r); !admitted {
				return
			}
			if s.serveTipUpdate(w, r, next) {
				return
			}
		}

		// 2. x402 payment — ONLY if this endpoint has a positive price.
		// If the operator hasn't set a broadcast price, x402 isn't a valid
		// alternative credential and we must fall through to the
		// auth-required branch below (rather than delegate to the payment
		// gate, which would pass through free for a zero-priced endpoint).
		if s.paymentGate != nil && s.paymentGate.priceForPath(r.URL.Path) > 0 {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			s.paymentGate.Middleware(next)(w, r)
			return
		}

		// 3. Endpoint disabled — neither auth nor effective payment configured
		if s.authToken == "" {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			writeError(w, http.StatusForbidden, "no auth token configured")
			return
		}

		// 4. Auth token configured but caller didn't supply valid one
		w.Header().Set("Access-Control-Allow-Origin", "*")
		writeError(w, http.StatusUnauthorized, "unauthorized — provide auth token or x402 payment")
	}
	return s.optionalPaidBRC31(h)
}
