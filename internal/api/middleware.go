package api

import "net/http"

func (s *Server) openRead(next http.HandlerFunc) http.HandlerFunc {
	gated := next
	if s.paymentGate != nil {
		gated = s.paymentGate.Middleware(gated)
	}
	if s.tokenGate != nil {
		gated = s.tokenGate.Middleware(gated)
	}
	// The operator is never charged on a read route — admit a valid
	// operator token before the payment/token gate chain even runs, so it
	// can neither 402 nor 401 them. Matches authOrPay.
	h := func(w http.ResponseWriter, r *http.Request) {
		if s.isOperatorToken(r) {
			next(w, r)
			return
		}
		gated(w, r)
	}
	if s.rateLimiter != nil {
		h = s.rateLimiter.Middleware(h)
	}
	return cors(credentialDependentRead(h))
}

// openPublic mounts a handler as public infrastructure: CORS + rate limiting,
// but WITHOUT the x402 payment gate or token gate. Use for endpoints that must
// serve unauthenticated on every node regardless of the operator's monetization
// config. openRead would otherwise route these through the payment gate, whose
// priceForPath charges any non-/content//.well-known/ path at the node's
// priceSats — so on a node with PriceSats>0 an openRead endpoint answers an
// unauthenticated GET with a 402 challenge. The chaintracks SPV-header source
// (findHeaderHexForHeight/findHeaderHexForBlockHash/getPresentHeight) does
// unauthenticated browser GETs
// and must never see a 402/token challenge, so it uses this path instead.
func (s *Server) openPublic(next http.HandlerFunc) http.HandlerFunc {
	h := next
	if s.rateLimiter != nil {
		h = s.rateLimiter.Middleware(h)
	}
	return cors(h)
}

// cors adds permissive CORS headers to open read endpoints. The
// Access-Control-Allow-Headers list MUST cover every custom header any
// canonical or legacy overlay route receives, otherwise browser
// preflight rejects the real request before it reaches the handler.
// Per the canonical OpenAPI spec at
// ts-stack/specs/overlay/overlay-http.yaml the canonical custom
// headers are:
//
//   - x-topics (legacy + canonical /submit; "X-Topics" preserved for
//     backward compat with existing apps)
//   - x-includes-off-chain-values (canonical /submit, vector
//     overlay.submit.8 prefixed-body opt-in)
//   - x-aggregation (canonical /lookup, vector overlay.lookup.3
//     binary-aggregated response opt-in)
//
// The last two headers are required so callers migrating to canonical /submit + /lookup with those
// opt-ins would have failed CORS preflight even though the routes
// themselves were CORS-wrapped.
func cors(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-App-Token, X-Anvil-Auth, X402-Proof, X-Bsv-Payment, X-Topics, x-includes-off-chain-values, x-aggregation, X-BSV-Topic, X-Overlay-Cursor, x-bsv-beef, x-bsv-sender, x-bsv-nonce, x-bsv-time, x-bsv-vout")
		// Expose the /overlay/query readiness headers so browser callers can read
		// them (custom response headers are hidden from JS unless exposed).
		w.Header().Set("Access-Control-Expose-Headers", "X-Overlay-Gasp-Enabled, X-Overlay-Gasp-Initial-Sync-Done, X-Overlay-Gasp-Last-Sync-Unix, X-Overlay-Gasp-Interval-Secs, X-Overlay-Truncated, X-Overlay-Cursor, X-Overlay-Omitted, X-BEEF-Source, X-BEEF-Subject-Proven, x-bsv-sats, x-bsv-server")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next(w, r)
	}
}
