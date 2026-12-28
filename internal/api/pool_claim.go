package api

import (
	"encoding/base64"
	"errors"
	"math"
	"net/http"
	"strconv"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/netguard"
)

// The public claim: POST /pool/{id}/claim, no login. A capability for one of
// the pool owner's queues (the same X-Anvil-Capability header a queue send
// uses, so the secret stays out of access logs) takes one single-use item;
// anything else gets the pool's reusable fallback.
const (
	// poolRefusedBody is the one answer for an unknown or malformed pool and
	// for a suspended owner's pool. A fixed byte string.
	poolRefusedBody = `{"status":"error","code":"ERR_POOL_REFUSED","description":"The pool refused the claim.","error":"The pool refused the claim."}`
	// poolEmptyBody is the one answer when nothing is left to claim.
	poolEmptyBody = `{"status":"error","code":"ERR_POOL_EMPTY","description":"The pool has nothing to claim.","error":"The pool has nothing to claim."}`
)

// The route scans (x402 catalog, release props) read the wrapper calls in
// each Handle call, so both patterns spell them out. The claim shares the
// queue send's CORS wrapper and the messagebox address limiter.
func (s *Server) registerPoolClaimRoutes() {
	s.mux.Handle("POST /pool/{id}/claim", queueCORS(messageboxRateLimit(s.messageboxLimiter, http.HandlerFunc(s.handlePoolClaim))))
	s.mux.Handle("OPTIONS /pool/{id}/claim", queueCORS(messageboxRateLimit(s.messageboxLimiter, http.HandlerFunc(s.handlePoolClaim))))
}

// handlePoolClaim serves one claim. The item is opaque: it is returned as
// base64 and never read. Nothing about the request (address, capability) is
// logged or stored; the address is reduced to a limiter key held in memory.
func (s *Server) handlePoolClaim(w http.ResponseWriter, r *http.Request) {
	store := s.queueStore()
	if store == nil {
		writeCodedError(w, http.StatusNotFound, "ERR_QUEUES_DISABLED", "Capability queues are not enabled on this node.")
		return
	}
	claim, err := store.Claim(capbox.ClaimRequest{
		Pool:       r.PathValue("id"),
		Capability: r.Header.Get(queueSecretHeader),
		Client:     rateLimitKey(clientIP(r, s.messageboxLimiter.trustProxy, s.messageboxLimiter.trustHops)),
		Factor:     requestLimitFactor(r),
	})
	if err != nil {
		poolClaimsRefused.Inc()
		s.writePoolClaimError(w, err)
		return
	}
	if claim.Kind == capbox.ClaimSingleUse {
		poolSingleUseClaims.Inc()
	} else {
		poolFallbackClaims.Inc()
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "success", "item": base64.StdEncoding.EncodeToString(claim.Item)})
}

func (s *Server) writePoolClaimError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, capbox.ErrPoolRefused):
		writeFixedPoolBody(w, poolRefusedBody)
	case errors.Is(err, capbox.ErrPoolEmpty):
		writeFixedPoolBody(w, poolEmptyBody)
	case errors.Is(err, capbox.ErrClaimLimited):
		w.Header().Set("Retry-After", strconv.Itoa(claimRetryAfter(err)))
		writeCodedError(w, http.StatusTooManyRequests, "ERR_RATE_LIMITED", "Too many claims. Please retry later.")
	default:
		// The error only: never the pool, capability, item or client address.
		s.logger.Error("pool claim failed", "error_class", netguard.ErrorClass(err))
		writeCodedError(w, http.StatusInternalServerError, "ERR_INTERNAL", "The claim could not be served.")
	}
}

// claimRetryAfter is the whole seconds until the limiter has a token, at
// least 1.
func claimRetryAfter(err error) int {
	var limited *capbox.ClaimLimitedError
	if errors.As(err, &limited) {
		if secs := int(math.Ceil(limited.RetryAfter.Seconds())); secs > 1 {
			return secs
		}
	}
	return 1
}

func writeFixedPoolBody(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusNotFound)
	_, _ = w.Write([]byte(body))
}
