// Package gateway implements Anvil's gateway mechanism: a host-based Router that serves either the
// node's existing API or a publisher's own domain, resolving which origin
// a domain serves through the ORDFS DNS TXT convention, gated by an
// operator-maintained sites allowlist.
//
// With [gateway] off, nothing in this package is constructed at all — see
// cmd/anvil's wiring helper — so a standard node's behaviour, config and
// output stay byte-for-byte what they are today. The one exception is a
// node with [content] serve = "scoped", gateway or not: it builds a
// ScopeIndex (scope_index.go), the same content scope a site is served by,
// for its API's /content routes.
//
// One daemon owns each data directory. cmd/anvil's lockAdvertDataDir takes
// the exclusive nodepost.LockDataDir lock for identity-enabled daemons.
// Enforcement without an identity is UNCERTAIN.
//
// The package separates version tracking, policy, and routing:
//
//   - Versions (versions.go) — BRC-159 tip tracking constructs its
//     own implementation in place of DefaultVersions and the wiring swaps
//     it in; nothing here or in SiteHandler needs to change.
//   - Policy (policy.go) — version and sequence tracking and certificate
//     issuance both gate on Policy.Allowed, so there is
//     exactly one allow rule for the whole mechanism.
//   - Router (this file) — mounts the same Router on 443/80 with TLS or on
//     the existing :9333 API listener.
package gateway

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// Router sends each request to the node's API or to a site's handler, by
// Host header, so one listener can serve both.
//
//   - A Host in APIIPs, equal to APIHost, or a loopback name (localhost, an IPv4
//     literal in 127.0.0.0/8, or ::1), reaches API. The loopback rule
//     keeps the local CLI and doctor working on a gateway node — they
//     reach the API at http://127.0.0.1:9333 and http://localhost:9333
//     (cmd/anvil/doctor.go:958, help.go:41-53) — and adds no exposure,
//     since the API is already public at APIHost or an address in APIIPs.
//     An empty APIHost is NEVER a wildcard, and an empty APIIPs matches
//     nothing. With neither configured, apart from isolated content hosts,
//     only a loopback Host reaches API — everything else is Sites' call
//     (fail closed).
//   - Any other Host is Sites' call: SiteHandler itself 404s a Host that
//     isn't an allowed site (see site.go's Policy check), which is how
//     "anything else: a plain 404" is actually reached — Router makes no
//     second allow-check of its own, so there is exactly one TXT lookup
//     path per request, not two.
//
// API is the existing API handler this wraps — srv.Handler(), the hook
// internal/api exports unchanged for exactly this purpose. Sites is
// nil-safe: a nil Sites 404s everything that isn't APIHost, in APIIPs,
// loopback, or an isolated content host. Nil Sites is only ever the case
// in a test or a degenerate wiring; cmd/anvil's real wiring always builds
// a SiteHandler when [gateway] is on, and internal/config's Load requires
// api_host or api_ips whenever [gateway] is enabled. With neither identity
// configured in production, gateway mode is off (no Router constructed at all).
type Router struct {
	API     http.Handler
	Mesh    http.Handler
	Sites   *SiteHandler
	APIHost string
	APIIPs  APIIPSet
	// IsolatedHost sends every direct child (including an invalid label) to
	// the API, whose isolation middleware validates the label or returns 404.
	IsolatedHost string
}

// ServeHTTP implements http.Handler.
func (rt *Router) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	host := normalizeHost(r.Host)
	apiHost := normalizeHost(rt.APIHost)
	isAPIIP := rt.APIIPs.MatchHost(r.Host)
	tlsServerName := ""
	if r.TLS != nil {
		tlsServerName = normalizeHost(r.TLS.ServerName)
	}
	namedMesh := !isAPIIP && apiHost != "" && host == apiHost && tlsServerName == apiHost
	ipMesh := isAPIIP && r.TLS != nil && r.TLS.ServerName == ""
	if (namedMesh || ipMesh) && r.URL.Path == "/mesh" {
		if r.ProtoMajor != 1 {
			http.Error(w, http.StatusText(http.StatusHTTPVersionNotSupported), http.StatusHTTPVersionNotSupported)
			return
		}
		if rt.Mesh == nil {
			http.NotFound(w, r)
			return
		}
		rt.Mesh.ServeHTTP(w, r)
		return
	}
	isolatedSuffix := "." + normalizeHost(rt.IsolatedHost)
	isIsolated := rt.IsolatedHost != "" && strings.HasSuffix(host, isolatedSuffix)
	if (apiHost != "" && host == apiHost) || isAPIIP || isLoopbackHost(host) || isIsolated {
		rt.API.ServeHTTP(w, r)
		return
	}
	if rt.Sites == nil {
		http.NotFound(w, r)
		return
	}
	rt.Sites.ServeHTTP(w, r)
}

// APIIPSet is the canonical set of IP addresses served by the API.
type APIIPSet map[netip.Addr]struct{}

func NewAPIIPSet(canonical []string) APIIPSet {
	if len(canonical) == 0 {
		return nil
	}
	ips := make(APIIPSet, len(canonical))
	for _, value := range canonical {
		if ip, err := netip.ParseAddr(value); err == nil {
			ips[ip] = struct{}{}
		}
	}
	return ips
}

// MatchHost reports whether a raw Host header names a configured API IP.
func (ips APIIPSet) MatchHost(rawHost string) bool {
	return len(ips) != 0 && ips.match(normalizeHost(rawHost)).IsValid()
}

func (ips APIIPSet) match(normalizedHost string) netip.Addr {
	if len(ips) != 0 {
		ip, _ := netip.ParseAddr(normalizedHost)
		if _, ok := ips[ip]; ok {
			return ip
		}
	}
	return netip.Addr{}
}

// normalizeHost applies Host normalisation — lower-case, strip an
// optional ":port" suffix (handling a bracketed IPv6 literal with no port
// too), then strip one trailing dot — so a request's Host header, a
// configured api_host and a sites-file domain entry all compare equal
// regardless of case or a trailing dot. Router, Policy and
// SiteHandler all normalise through this one function.
func normalizeHost(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	} else if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	}
	host = strings.ToLower(host)
	host = strings.TrimSuffix(host, ".")
	return host
}

// isLoopbackHost reports whether host (already normalised) is one of the
// loopback names: "localhost", an IPv4 literal in 127.0.0.0/8, or ::1.
func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
