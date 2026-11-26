package api

import (
	"net/http"
)

// clientKeyFor is the key r's client is counted under: the node's rate-limit
// key (rateLimitKey, auth.go) for the client address that the server's
// trust_proxy settings choose (newServerPaymentGate), or, for a gate built
// without them, the address chosen with trust_proxy off, as the rate limiter
// chooses it by default.
func (pg *PaymentGate) clientKeyFor(r *http.Request) string {
	if pg.clientKey != nil {
		return pg.clientKey(r)
	}
	return rateLimitKey(clientIP(r, false, 1))
}
