package api

import (
	"net/http"

	"github.com/BSVanon/Anvil/internal/sidecar"
)

// limitSidecarClient applies an entry's per-client forward limit
// (client_rate_per_min). It answers 429 and returns true when the caller is
// over it. A BRC-31 entry counts each caller by its verified identity; an
// auth=none entry counts each client address (rateLimitKey, which groups an
// IPv6 caller by its /64). The key is only a bucket name and is never logged.
// The operator (token or admin identity) is not limited: the route is already
// free to them, the limit exists to keep strangers fair, and behind a proxy
// that is not trusted every client shares one address key, which would
// otherwise lock the operator out with them. An entry with no limit costs one
// field test.
func (s *Server) limitSidecarClient(w http.ResponseWriter, r *http.Request, entry sidecar.Entry) bool {
	if !entry.ClientLimited() || s.operatorAuthorized(r) {
		return false
	}
	var key string
	if entry.Auth == "brc31" {
		identity, ok := sidecarIdentity(r, entry)
		if !ok {
			return false // The request is refused for want of BRC-31 below.
		}
		key = "id:" + identity
	} else {
		key = "ip:" + rateLimitKey(clientIP(r, s.messageboxLimiter.trustProxy, s.messageboxLimiter.trustHops))
	}
	if s.sidecars.AllowClient(entry, key) {
		return false
	}
	w.Header().Set("Retry-After", "1")
	writeSidecarFailure(w, r, sidecar.RateLimited())
	return true
}
