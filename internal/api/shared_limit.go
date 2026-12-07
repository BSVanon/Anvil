package api

import (
	"net/http"

	"github.com/BSVanon/Anvil/internal/clientkey"
)

// requestLimitFactor is how many ordinary clients' allowance r's limit key
// stands for. A request that carries no client address (an OHTTP inner
// request, whose outer address belongs to the relay) is counted under one
// shared key, given ohttp.shared_limit_factor times one client's allowance
// (clientkey.WithSharedLimitFactor); every other request counts as one client.
// The per-address limiters that do not go through RateLimiter.AllowN or the
// route guard apply it to their own allowance.
func requestLimitFactor(r *http.Request) int {
	if clientkey.HasClientAddress(r) {
		return 1
	}
	return clientkey.SharedLimitFactor(r)
}
