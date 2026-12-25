package api

import (
	"net/http"

	"github.com/bsv-blockchain/go-bsv-middleware/pkg/middleware"
)

type brc31AuthFactory interface {
	HTTPHandler(http.Handler) http.Handler
}

// initPaidBRC31Auth creates the session manager before routes are assembled so
// every route that may charge can accept (but never require) BRC-104 auth. The
// messagebox and paid-route factories share these sessions and the handshake.
func (s *Server) initPaidBRC31Auth() {
	s.brc31Sessions = newBRC31SessionManager(s.brc31PendingTTL, s.brc31MaxSessions, s.brc31MaxPerSource, s.brc31MaxPerIdentity)
	s.brc31Sessions.setAllowedMembers(s.memberGASP.AllowedPeers)
	s.brc31BodyPatterns = make(map[string]struct{})
	for _, pattern := range paidBRC31Patterns {
		s.brc31BodyPatterns[pattern] = struct{}{}
	}
	s.brc31PaidAuth = middleware.NewAuth(s.nodeWallet,
		middleware.WithAuthAllowUnauthenticated(),
		middleware.WithAuthCertificateWaitTimeout(s.brc31WaitTimeout),
		middleware.WithAuthSessionManager(s.brc31Sessions),
		middleware.WithAuthLogger(s.logger),
	)
}

var paidBRC31Patterns = []string{
	"GET /status", "GET /stats", "GET /headers/tip", "GET /headers/range", "GET /tx/{txid}/beef",
	"GET /data", "GET /data/subscribe", "POST /data", "POST /broadcast", "GET /overlay/lookup",
	"GET /topics", "GET /topics/{topic...}", "GET /identity/{pubkey}", "GET /mempool/watch",
	"GET /mempool/watch/history", "GET /mempool/watch/subscribe", "POST /relay/q",
	"POST /q/{id}",
}

func isPaidBRC31Pattern(pattern string) bool {
	for _, paid := range paidBRC31Patterns {
		if pattern == paid {
			return true
		}
	}
	return false
}

// optionalPaidBRC31 authenticates signed requests before PaymentGate sees
// them. Requests without BRC-104 headers pass through unchanged, preserving the
// raw-EF, BRC-121, bearer-token and signed-envelope paths.
func (s *Server) optionalPaidBRC31(next http.HandlerFunc) http.HandlerFunc {
	if s.brc31PaidAuth == nil {
		return next
	}
	// The unwrap runs after signature verification over the wire bytes
	// (BRC-118 §6.1), and only for a route whose table row opts in.
	authed := brc31FixedAuthFailure(s.brc31PaidAuth, s.unwrapBRC105Multipart(http.HandlerFunc(next)))
	bounded := s.boundBRC31Body(nil, authed)
	paidHeaders := s.paymentGate != nil && s.paymentGate.brc105 != nil
	return func(w http.ResponseWriter, r *http.Request) {
		if paidHeaders {
			w.Header().Set("Access-Control-Allow-Headers", corsPaidAllowedHeaders)
			w.Header().Set("Access-Control-Expose-Headers", corsPaidExposedHeaders)
		}
		if scopedCallScope(r) != "" {
			next(w, r)
			return
		}
		bounded.ServeHTTP(w, r)
	}
}

func (s *Server) paidCORSAllowedHeaders() string {
	if s.paymentGate != nil && s.paymentGate.brc105 != nil {
		return corsPaidAllowedHeaders
	}
	return corsAllowedHeaders
}

func (s *Server) paidCORSExposedHeaders() string {
	if s.paymentGate != nil && s.paymentGate.brc105 != nil {
		return corsPaidExposedHeaders
	}
	return corsExposedHeaders
}
