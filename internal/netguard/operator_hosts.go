package netguard

import (
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
)

// operatorHosts is the set of origins (scheme, host and port) the operator
// configured as overlay peers and trackers. Nil means the daemon has not set
// it, and every host http.DefaultClient reaches is then dialed as a Trusted
// host, as before.
var operatorHosts atomic.Pointer[map[string]struct{}]

// SetOperatorHosts tells the guard on http.DefaultClient which origins the
// operator named: overlay.named_peers, overlay.ship_trackers and
// overlay.slap_trackers. An entry is a URL or a host[:port]. It names one
// origin: scheme, host and port, with the scheme's default port filled in
// (http and ws 80, https and wss 443). An entry with no scheme names both the
// http and the https origin on that port. From then on a request through the
// installed http.DefaultClient to any other origin is sent as a Public client
// sends it (public addresses only, https only, the destination's address
// checked at the dial, redirect hops included), because every other origin
// that client reaches was learned from the network: an advertisement, a
// tracker's answer. A private host named on one port is therefore not trusted
// on another. Calling it with no entries leaves nothing trusted. The node
// calls it once, at start, with its configuration; a process that never calls
// it keeps every host trusted.
func SetOperatorHosts(entries []string) {
	hosts := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		for _, key := range entryKeys(entry) {
			hosts[key] = struct{}{}
		}
	}
	operatorHosts.Store(&hosts)
}

// defaultPort is the port a scheme uses when a URL names none.
func defaultPort(scheme string) string {
	switch scheme {
	case "http", "ws":
		return "80"
	case "https", "wss":
		return "443"
	}
	return ""
}

// originKey is the comparison key of one origin: scheme://host:port, lower
// case, with the scheme's default port filled in.
func originKey(scheme, host, port string) string {
	scheme = strings.ToLower(scheme)
	if port == "" {
		port = defaultPort(scheme)
	}
	return scheme + "://" + net.JoinHostPort(normalizeHost(host), port)
}

// entryKeys returns the origin keys a configured URL or host[:port] names.
func entryKeys(entry string) []string {
	entry = strings.TrimSpace(entry)
	if entry == "" {
		return nil
	}
	if strings.Contains(entry, "://") {
		u, err := url.Parse(entry)
		if err != nil || u.Hostname() == "" {
			return nil
		}
		return []string{originKey(u.Scheme, u.Hostname(), u.Port())}
	}
	host, port := strings.Trim(entry, "[]"), ""
	if h, p, err := net.SplitHostPort(entry); err == nil {
		host, port = h, p
	}
	if host == "" {
		return nil
	}
	return []string{originKey("http", host, port), originKey("https", host, port)}
}

// requestKey is the origin key of a request's URL.
func requestKey(u *url.URL) string {
	return originKey(u.Scheme, u.Hostname(), u.Port())
}

// trustedOrigin reports whether key is an origin the operator named, or one an
// operator-named peer announced.
func trustedOrigin(hosts map[string]struct{}, key string) bool {
	if _, ok := hosts[key]; ok {
		return true
	}
	return announcedTrusted(key)
}

// publicRoute reports whether a request through the installed DefaultClient
// must be sent as a Public client sends it: the operator's host list is set
// and the request's origin is not on it. It is judged for every hop of a
// redirect, and a hop that follows a Public one is Public too, so a host
// learned from the network cannot hand the client on to an operator host.
func publicRoute(req *http.Request) bool {
	hosts := operatorHosts.Load()
	if hosts == nil {
		return false
	}
	if !trustedOrigin(*hosts, requestKey(req.URL)) {
		return true
	}
	// An earlier hop of this redirect chain that was Public makes every later
	// hop Public. A hop whose request is unknown is treated as Public.
	for prior := req.Response; prior != nil; prior = prior.Request.Response {
		if prior.Request == nil || !trustedOrigin(*hosts, requestKey(prior.Request.URL)) {
			return true
		}
	}
	return false
}

// OperatorTrusts reports whether a request to rawURL, as the first hop of a
// request through the installed DefaultClient, is sent as a Trusted host's is:
// the operator's host list is unset, or names that origin, or an
// operator-named peer announced it. It reads state only and makes no call.
func OperatorTrusts(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" {
		return false
	}
	hosts := operatorHosts.Load()
	if hosts == nil {
		return true
	}
	return trustedOrigin(*hosts, requestKey(u))
}

// route returns the transport that carries req: the Public one for an origin
// the operator did not name, else the base.
func (g *guard) route(req *http.Request) http.RoundTripper {
	if g.public != nil && publicRoute(req) {
		return g.public
	}
	return g.base
}
