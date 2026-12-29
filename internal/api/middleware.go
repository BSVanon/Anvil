package api

import (
	"net/http"
	"strings"

	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
)

const corsAllowedHeaders = "Content-Type, Authorization, X-App-Token, X-Anvil-Auth, X402-Proof, X-Bsv-Payment, X-Topics, x-includes-off-chain-values, x-aggregation, X-BSV-Topic, X-Overlay-Cursor, X-Overlay-Want-Complete, x-bsv-beef, x-bsv-sender, x-bsv-nonce, x-bsv-time, x-bsv-vout, x-bsv-channel, x-bsv-channel-seq, x-bsv-channel-amount, x-bsv-channel-sig"

const corsExposedHeaders = "X-Overlay-Gasp-Enabled, X-Overlay-Gasp-Initial-Sync-Done, X-Overlay-Gasp-Last-Sync-Unix, X-Overlay-Gasp-Interval-Secs, " + gaspstatus.TopicSyncDoneHeader + ", X-Overlay-Truncated, X-Overlay-Cursor, X-Overlay-Omitted, X-Overlay-Complete, X-Overlay-Total, X-BEEF-Source, X-BEEF-Subject-Proven, x-bsv-sats, x-bsv-server, x-bsv-channel-accept, x-bsv-channel-terms, x-bsv-channel-seq, x-bsv-channel-amount, x-bsv-channel-balance, x-bsv-channel-error, Retry-After"

const corsPaidAllowedHeaders = corsAllowedHeaders + ", X-BSV-Auth-Version, X-BSV-Auth-Message-Type, X-BSV-Auth-Identity-Key, X-BSV-Auth-Nonce, X-BSV-Auth-Your-Nonce, X-BSV-Auth-Signature, X-BSV-Auth-Request-ID, X-BSV-Auth-Requested-Certificates"

const corsPaidExposedHeaders = corsExposedHeaders + ", X-BSV-Payment-Version, X-BSV-Payment-Satoshis-Required, X-BSV-Payment-Derivation-Prefix, X-BSV-Payment-Satoshis-Paid, X-BSV-Auth-Version, X-BSV-Auth-Message-Type, X-BSV-Auth-Identity-Key, X-BSV-Auth-Nonce, X-BSV-Auth-Your-Nonce, X-BSV-Auth-Signature, X-BSV-Auth-Request-ID, X-BSV-Auth-Requested-Certificates"

func setBRC105Transports(headers http.Header, value string) {
	headers.Set(headerBRC105Transports, value)
	if exposed := headers.Get("Access-Control-Expose-Headers"); exposed == corsPaidExposedHeaders {
		headers.Set("Access-Control-Expose-Headers", exposed+", "+headerBRC105Transports)
	}
}

func (s *Server) openRead(next http.HandlerFunc) http.HandlerFunc {
	gated := next
	if s.paymentGate != nil {
		gated = s.paymentGate.Middleware(gated)
	} else if s.paymentCertificates != nil {
		gated = s.paymentCertificates.wrap(gated) // a gated route stays gated unpriced
	}
	if s.tokenGate != nil {
		gated = s.tokenGate.Middleware(gated)
	}
	// The operator is never charged on a read route — admit a valid
	// operator token before the payment/token gate chain even runs, so it
	// can neither 402 nor 401 them. Matches authOrPay.
	h := func(w http.ResponseWriter, r *http.Request) {
		if s.isOperatorToken(r) || scopedCallScope(r) != "" {
			next(w, r)
			return
		}
		gated(w, r)
	}
	if s.rateLimiter != nil {
		read := h
		limited := s.rateLimiter.Middleware(read)
		h = func(w http.ResponseWriter, r *http.Request) {
			if scopedCallScope(r) != "" {
				read(w, r)
				return
			}
			limited(w, r)
		}
	}
	h = s.optionalPaidBRC31(h)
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
	return s.openPublicWithMethods(next, corsDefaultMethods)
}

func (s *Server) openPublicWithMethods(next http.HandlerFunc, methods string) http.HandlerFunc {
	h := next
	if s.rateLimiter != nil {
		h = s.rateLimiter.Middleware(h)
	}
	return corsWithMethods(h, methods)
}

func (s *Server) writePaidPreflight(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
	allowed, exposed := s.paidCORSAllowedHeaders(), s.paidCORSExposedHeaders()
	// Cross-origin isolated apps can use signed wallet requests independently
	// of whether this node charges. With isolation off, preserve the pre-S9
	// preflight byte-for-byte, including its smaller free-node header lists.
	if s.isolatedHost != "" && strings.Contains(strings.ToLower(r.Header.Get("Access-Control-Request-Headers")), "x-bsv-auth-") {
		allowed, exposed = corsPaidAllowedHeaders, corsPaidExposedHeaders
	}
	w.Header().Set("Access-Control-Allow-Headers", allowed)
	w.Header().Set("Access-Control-Expose-Headers", exposed)
	w.WriteHeader(http.StatusNoContent)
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
	return corsWithMethods(next, corsDefaultMethods)
}

const corsDefaultMethods = "GET, POST, DELETE, OPTIONS"

func corsWithMethods(next http.HandlerFunc, methods string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", methods)
		w.Header().Set("Access-Control-Allow-Headers", corsAllowedHeaders)
		// Expose the /overlay/query readiness headers so browser callers can read
		// them (custom response headers are hidden from JS unless exposed).
		w.Header().Set("Access-Control-Expose-Headers", corsExposedHeaders)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next(w, r)
	}
}
