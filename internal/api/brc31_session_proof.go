package api

import (
	"net/http"

	"github.com/bsv-blockchain/go-bsv-middleware/pkg/middleware"
)

// brc31YourNonceHeader names the session a general message belongs to: the
// server's own session nonce, which the SDK uses to look the session up.
const brc31YourNonceHeader = "X-BSV-Auth-Your-Nonce"

// markVerified wraps the handler behind the BRC-31 middleware. The middleware
// calls it only for a general message whose signature has verified, and puts
// the verified sender on the request. That is the proof the identity cap needs:
// the session named by the message's Your-Nonce header now holds an identity
// whose key signed a message through it. Anvil's middleware is the hook rather
// than the SDK's session update after a general message, because only here are
// the session and the verified sender both known; the SDK does not check that
// the sender is the identity the session was opened with, and proveSession
// does.
func (m *brc31SessionManager) markVerified(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if identity, err := middleware.ShouldGetAuthenticatedIdentity(r.Context()); err == nil && identity != nil {
			m.proveSession(r.Header.Get(brc31YourNonceHeader), identity.ToDERHex())
		}
		next.ServeHTTP(w, r)
	})
}
