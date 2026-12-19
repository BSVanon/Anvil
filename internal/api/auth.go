package api

import (
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/clientkey"
	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/sidecar"
)

func operatorTokenDigest(token string) [sha256.Size]byte {
	return sha256.Sum256([]byte(token))
}

// matchesOperatorToken does an exact, constant-time comparison of SHA-256
// digests, so a wrong length is no faster than a wrong byte. Returns false
// immediately when candidate is empty or no token is configured.
func (s *Server) matchesOperatorToken(candidate string) bool {
	if s.authToken == "" || candidate == "" {
		return false
	}
	candidateDigest := operatorTokenDigest(candidate)
	configuredDigest := operatorTokenDigest(s.authToken)
	return subtle.ConstantTimeCompare(candidateDigest[:], configuredDigest[:]) == 1
}

// isOperatorToken reports whether r carries this node's operator token via
// EITHER "X-Anvil-Auth: <token>" or "Authorization: Bearer <token>", each
// checked independently and in constant time. A stale or wrong value in one
// header must never hide a correct value in the other — checking them in a
// fixed "X-Anvil-Auth wins if present" order would do exactly that, so
// neither header gets priority over the other. This is the ONLY credential
// that may unlock a `private` envelope or its metadata (see isAuthed below)
// and the one that admits a read for free regardless of any payment/token
// gate (see Server.openRead, server.go). requireAuth and requireAuthSSE
// share this same check. Returns false when no operator token is configured.
func (s *Server) isOperatorToken(r *http.Request) bool {
	if s.matchesOperatorToken(r.Header.Get("X-Anvil-Auth")) {
		return true
	}
	if auth := r.Header.Get("Authorization"); len(auth) > 7 && auth[:7] == "Bearer " {
		return s.matchesOperatorToken(auth[7:])
	}
	return false
}

// requireAuth rejects requests that don't carry this node's operator token
// (isOperatorToken: X-Anvil-Auth or Authorization: Bearer, either one, in
// constant time). If no auth token is configured, ALL writes are rejected —
// secure by default.
func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Handle CORS preflight for authenticated endpoints
		if r.Method == http.MethodOptions {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-App-Token, X-Anvil-Auth, Authorization, X402-Proof")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
			w.WriteHeader(http.StatusNoContent)
			return
		}

		if s.authToken == "" {
			writeError(w, http.StatusForbidden, "no auth token configured — write endpoints disabled")
			return
		}

		if !s.isOperatorToken(r) {
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		// Add CORS headers to authenticated responses too
		w.Header().Set("Access-Control-Allow-Origin", "*")
		next(w, r)
	}
}

// requireAuthSSE is the header-only operator gate for legacy SSE routes.
// The broad node credential is never accepted from a URL query parameter.
func (s *Server) requireAuthSSE(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-Anvil-Auth, Authorization")
			w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
			w.WriteHeader(http.StatusNoContent)
			return
		}

		if s.authToken == "" {
			writeError(w, http.StatusForbidden, "no auth token configured")
			return
		}

		if !s.isOperatorToken(r) {
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		w.Header().Set("Access-Control-Allow-Origin", "*")
		next(w, r)
	}
}

// isAuthed reports whether the request is authenticated: this node's
// operator token (isOperatorToken, above) or a scoped private read from
// the control listener. A verified
// x402 payment (withPayment, paid_outputs_context.go) and a validated app
// token (appTokenTopic, app_token_context.go) are never sufficient on their
// own. What either one unlocks of a monetized payload is decided per
// envelope, by envelopeCovered (envelope_redaction.go).
func (s *Server) isAuthed(r *http.Request) bool {
	return s.isOperatorToken(r) || scopedCallScope(r) == sidecar.ScopePrivateRead
}

// latestVisibleEnvelope returns the newest envelope on a topic that the caller
// may see: for unauthenticated callers (isAuthed=false) Private envelopes are
// skipped, so a private meta:/identity: envelope never leaks through the
// discovery/identity helper reads; authenticated callers get the newest
// regardless. Returns nil if none is visible. Used for the small, low-cardinality
// meta:/identity: topics.
func (s *Server) latestVisibleEnvelope(topic string, isAuthed bool) *envelope.Envelope {
	if s.envelopeStore == nil {
		return nil
	}
	if isAuthed {
		envs, _ := s.envelopeStore.QueryExactTopicAll(topic, 1)
		if len(envs) > 0 {
			return envs[0]
		}
		return nil
	}
	envs, _ := s.queryPublicEnvelopes(topic, 1, 0)
	if len(envs) > 0 {
		return envs[0]
	}
	return nil
}

// RateLimiter implements a token-bucket rate limiter keyed by client IP.
// Zero-value is not usable — use NewRateLimiter.
type RateLimiter struct {
	mu         sync.Mutex
	buckets    map[rateLimiterKey]*bucket
	rate       int           // tokens per second
	burst      int           // max tokens (burst capacity)
	cleanup    time.Duration // how often to evict stale entries
	trustProxy bool          // if true, honor X-Forwarded-For hop selection
	trustHops  int           // number of trusted proxy hops when trustProxy is true
}

type rateLimiterKey struct {
	value  string
	factor int
}

type bucket struct {
	tokens   float64
	lastSeen time.Time
}

// NewRateLimiter creates a rate limiter. rate is requests/second, burst
// is the maximum burst size (defaults to rate if zero). If trustProxy
// is true, X-Forwarded-For is used for client IP; otherwise RemoteAddr only.
func NewRateLimiter(rate int, trustProxy bool) *RateLimiter {
	if rate <= 0 {
		rate = 100
	}
	burst := rate
	if burst < 10 {
		burst = 10
	}
	return newRateLimiter(rate, burst, trustProxy, 1)
}

// NewRateLimiterWithBurst creates a rate limiter with an explicit burst size
// and trusted proxy hop count. A non-positive burst defaults to the rate.
func NewRateLimiterWithBurst(rate, burst int, trustProxy bool, trustHops int) *RateLimiter {
	if rate <= 0 {
		rate = 100
	}
	if burst <= 0 {
		burst = rate
	}
	return newRateLimiter(rate, burst, trustProxy, trustHops)
}

func newRateLimiter(rate, burst int, trustProxy bool, trustHops int) *RateLimiter {
	if trustHops < 1 {
		trustHops = 1
	}
	rl := &RateLimiter{
		buckets:    make(map[rateLimiterKey]*bucket),
		rate:       rate,
		burst:      burst,
		cleanup:    5 * time.Minute,
		trustProxy: trustProxy,
		trustHops:  trustHops,
	}
	go rl.evictLoop()
	return rl
}

// Allow checks whether a request from the given key should be allowed.
func (rl *RateLimiter) Allow(key string) bool { return rl.AllowN(key, 1) }

// AllowN charges n tokens at once: it allows the call only when the bucket
// holds n, so a request that fans out into n units of work is limited by the
// work and not only by the request count.
func (rl *RateLimiter) AllowN(key string, n int) bool {
	return rl.allowN(rateLimiterKey{value: key, factor: 1}, n)
}

func (rl *RateLimiter) allowRequestN(r *http.Request, n int) bool {
	return rl.allowN(requestRateLimiterKey(r, rl.trustProxy, rl.trustHops), n)
}

func (rl *RateLimiter) allowN(key rateLimiterKey, n int) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	if n < 1 {
		n = 1
	}
	need := float64(n)
	now := time.Now()
	factor := max(1, key.factor)
	burst := rl.burst * factor
	rate := rl.rate * factor
	b, ok := rl.buckets[key]
	if !ok {
		if need > float64(burst) {
			return false
		}
		rl.buckets[key] = &bucket{tokens: float64(burst) - need, lastSeen: now}
		return true
	}

	// Refill tokens based on elapsed time
	elapsed := now.Sub(b.lastSeen).Seconds()
	b.tokens += elapsed * float64(rate)
	if b.tokens > float64(burst) {
		b.tokens = float64(burst)
	}
	b.lastSeen = now

	if b.tokens < need {
		return false
	}
	b.tokens -= need
	return true
}

// Middleware returns an http.HandlerFunc wrapper that rate-limits by client IP.
func (rl *RateLimiter) Middleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !rl.allowRequestN(r, 1) {
			w.Header().Set("Retry-After", "1")
			writeError(w, http.StatusTooManyRequests, "rate limit exceeded")
			return
		}
		next(w, withRateAdmission(r, rl))
	}
}

// evictLoop periodically removes stale entries to prevent unbounded memory growth.
func (rl *RateLimiter) evictLoop() {
	ticker := time.NewTicker(rl.cleanup)
	defer ticker.Stop()
	for range ticker.C {
		rl.mu.Lock()
		cutoff := time.Now().Add(-rl.cleanup)
		for k, b := range rl.buckets {
			if b.lastSeen.Before(cutoff) {
				delete(rl.buckets, k)
			}
		}
		rl.mu.Unlock()
	}
}

// clientIP extracts a canonical client IP using the configured proxy trust
// semantics (clientkey.IP, which the overlay route guard shares).
func clientIP(r *http.Request, trustProxy bool, hops int) string {
	if !clientkey.HasClientAddress(r) {
		return clientkey.NoClientAddressLimitKey
	}
	return clientkey.IP(r, trustProxy, hops)
}

// rateLimitKey is the bucket key for ip: ip itself, or the /64 of an IPv6
// address (clientkey.Key).
func rateLimitKey(ip string) string { return clientkey.Key(ip) }

func requestRateLimiterKey(r *http.Request, trustProxy bool, hops int) rateLimiterKey {
	if !clientkey.HasClientAddress(r) {
		return rateLimiterKey{value: clientkey.NoClientAddressLimitKey, factor: clientkey.SharedLimitFactor(r)}
	}
	return rateLimiterKey{value: rateLimitKey(clientIP(r, trustProxy, hops)), factor: 1}
}
