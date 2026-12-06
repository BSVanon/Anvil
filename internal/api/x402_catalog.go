package api

import (
	"sort"
	"strings"
	"sync"
)

// PaidEndpoint is one priced route in /.well-known/x402. The catalog test
// (x402_catalog_test.go) reads the route table and fails when a route mounted
// behind a payment wrapper has no entry here or in handlers_x402_discovery.go.
type PaidEndpoint struct {
	Method      string
	Path        string // the route pattern's path, so the price lookup matches
	Description string
	Note        string
	// Available says whether the running server serves the route. A route it
	// does not serve is not listed, so the catalog agrees with the services
	// block of /.well-known/anvil. Nil means always served.
	Available func(*Server) bool
}

var (
	paidEndpointsMu sync.Mutex
	paidEndpoints   = []PaidEndpoint{
		{Method: "GET", Path: "/data", Available: hasEnvelopeStore,
			Description: "Query signed data envelopes by topic. Use ?topic=<name>&limit=<n>"},
		{Method: "POST", Path: "/data", Available: hasEnvelopeStore,
			Description: "Publish a signed data envelope. Requires auth token OR x402 payment (authOrPay)."},
		{Method: "GET", Path: "/data/subscribe", Description: "Live stream of envelopes for a topic (server-sent events)"},
		{Method: "GET", Path: "/overlay/lookup", Available: func(s *Server) bool { return s.overlayDir != nil },
			Description: "Discover other nodes in the mesh via overlay registrations. Use ?topic=anvil:mainnet"},
		{Method: "GET", Path: "/headers/range", Description: "A range of block headers for SPV proof builders"},
		{Method: "GET", Path: "/topics", Available: hasEnvelopeStore, Description: "List published data topics"},
		{Method: "GET", Path: "/topics/{topic...}", Available: hasEnvelopeStore,
			Description: "One published data topic and its recent envelopes"},
		{Method: "GET", Path: "/identity/{pubkey}", Available: hasEnvelopeStore,
			Description: "Look up a published identity by public key"},
		{Method: "GET", Path: "/mempool/watch", Available: hasWatcher, Description: "List the addresses this node watches"},
		{Method: "GET", Path: "/mempool/watch/history", Available: hasWatcher,
			Description: "Recent transactions seen for watched addresses"},
		{Method: "GET", Path: "/mempool/watch/subscribe", Available: hasWatcher,
			Description: "Live stream of transactions for watched addresses (server-sent events)"},
	}
)

func hasEnvelopeStore(s *Server) bool { return s.envelopeStore != nil }
func hasWatcher(s *Server) bool       { return s.watcher != nil }

// RegisterPaidEndpoint adds a priced route to /.well-known/x402. A feature that
// mounts a route behind a payment wrapper calls this from an init function in
// its own file, with the same path string as its route pattern.
func RegisterPaidEndpoint(e PaidEndpoint) {
	paidEndpointsMu.Lock()
	defer paidEndpointsMu.Unlock()
	paidEndpoints = append(paidEndpoints, e)
}

// perTopicPricedPaths are routes whose charge can also depend on the topic
// (topic monetization), so the listed price is only the node's own price.
var perTopicPricedPaths = map[string]bool{"/data": true, "/data/subscribe": true}

// handlerPricedPaths are routes whose handler prices each request itself (the
// storage upload and renewal, from the file's size and retention). The gate's
// entry for each is the least a request costs, set by the node at startup, so
// the catalog lists that price as a minimum, not as a fixed price.
var handlerPricedPaths = map[string]bool{"/upload": true, "/renew": true}

// HandlerPricedPaths lists the handler-priced routes in path order, for the
// startup code that sets each one's minimum in the gate.
func HandlerPricedPaths() []string {
	out := make([]string, 0, len(handlerPricedPaths))
	for path := range handlerPricedPaths {
		out = append(out, path)
	}
	sort.Strings(out)
	return out
}

// priceMayVary reports whether the price listed for a route can differ from
// what the gate charges a request: a templated path (an operator may price a
// concrete path), a per-topic priced route, or a handler-priced route.
func priceMayVary(path string) bool {
	return strings.Contains(path, "{") || perTopicPricedPaths[path] || handlerPricedPaths[path]
}

// annotatePriceVariation marks entries whose price can vary with price_varies
// and a note, keeping a note the entry already has. A handler-priced route is
// also marked price_is_minimum.
func annotatePriceVariation(entries []map[string]interface{}) {
	for _, entry := range entries {
		path, _ := entry["path"].(string)
		if !priceMayVary(path) {
			continue
		}
		entry["price_varies"] = true
		if handlerPricedPaths[path] {
			entry["price_is_minimum"] = true
			if _, ok := entry["note"]; !ok {
				entry["note"] = "handler-priced: the listed price is the least a request costs; the handler prices each request"
			}
			continue
		}
		if _, ok := entry["note"]; !ok {
			entry["note"] = "price may vary: listed price is the node's price for this route; a concrete path or topic can be priced differently"
		}
	}
}

// paidRouteServed reports whether the server serves a registered route. Routes
// not in the registry are served unconditionally.
func paidRouteServed(s *Server, method, path string) bool {
	paidEndpointsMu.Lock()
	defer paidEndpointsMu.Unlock()
	for _, e := range paidEndpoints {
		if e.Method == method && e.Path == path && e.Available != nil {
			return e.Available(s)
		}
	}
	return true
}

// registeredPaidEndpoints renders the served registered routes with their live
// price.
func (s *Server) registeredPaidEndpoints(priceFor func(string) int) []map[string]interface{} {
	paidEndpointsMu.Lock()
	defer paidEndpointsMu.Unlock()
	out := make([]map[string]interface{}, 0, len(paidEndpoints))
	for _, e := range paidEndpoints {
		if e.Available != nil && !e.Available(s) {
			continue
		}
		entry := map[string]interface{}{
			"method":      e.Method,
			"path":        e.Path,
			"price":       priceFor(e.Path),
			"description": e.Description,
		}
		if e.Note != "" {
			entry["note"] = e.Note
		}
		out = append(out, entry)
	}
	return out
}
