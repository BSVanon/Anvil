// Package clientkey derives the key the node's per-client limits count a
// request under: its client's address, chosen by the API's trust_proxy
// settings, with an IPv6 address grouped by its /64. The API's rate limiters
// (internal/api) and the overlay route guard (internal/overlay/routeguard)
// share it, so a client is the same client to both.
package clientkey

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

type withoutClientAddressKey struct{}
type sharedLimitFactorKey struct{}

// NoClientAddressLimitKey is the reserved bucket key for requests without a
// real client address. A NUL cannot occur in a network address, so the shared
// bucket cannot collide with a real client's key.
const NoClientAddressLimitKey = "\x00no-client-address"

// WithoutClientAddress marks an in-process request that has no originating
// client address. RemoteAddr can still hold a fixed non-routable sentinel for
// compatibility, but admission charges the reserved shared key rather than
// treating that sentinel as a real client's address.
func WithoutClientAddress(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), withoutClientAddressKey{}, true))
}

// HasClientAddress reports whether address-keyed admission may use the
// request's peer address.
func HasClientAddress(r *http.Request) bool {
	without, _ := r.Context().Value(withoutClientAddressKey{}).(bool)
	return !without
}

// WithSharedLimitFactor records how many ordinary clients' allowance a shared
// no-address bucket receives. It has no effect while HasClientAddress is true.
func WithSharedLimitFactor(r *http.Request, factor int) *http.Request {
	if factor < 1 {
		factor = 1
	}
	return r.WithContext(context.WithValue(r.Context(), sharedLimitFactorKey{}, factor))
}

// SharedLimitFactor returns the configured multiplier for a no-address
// request. Requests not carrying one get one ordinary client's allowance.
func SharedLimitFactor(r *http.Request) int {
	factor, _ := r.Context().Value(sharedLimitFactorKey{}).(int)
	if factor < 1 {
		return 1
	}
	return factor
}

// IP extracts a canonical client IP using the configured proxy trust
// semantics. Local reverse proxies are trusted for their rightmost XFF entry
// even when trustProxy is disabled, which preserves per-client buckets for the
// shipped local nginx deployment without trusting direct remote clients.
func IP(r *http.Request, trustProxy bool, hops int) string {
	peer := Peer(r)
	entries := xForwardedForEntries(r.Header.Values("X-Forwarded-For"))
	if len(entries) == 0 {
		return peer
	}

	chosen := ""
	if trustProxy {
		if hops < 1 {
			hops = 1
		}
		idx := len(entries) - hops
		if idx < 0 {
			idx = 0
		}
		chosen = entries[idx]
	} else if ip := net.ParseIP(peer); ip != nil && ip.IsLoopback() {
		chosen = entries[len(entries)-1]
	}
	if chosen == "" {
		return peer
	}
	if ip := parseForwardedIP(chosen); ip != nil {
		return ip.String()
	}
	return peer
}

// Peer is the address of r's connection, the host of r.RemoteAddr in its
// canonical form when it is an IP address.
func Peer(r *http.Request) string {
	addr := r.RemoteAddr
	if host, _, err := net.SplitHostPort(addr); err == nil {
		addr = host
	}
	if ip := net.ParseIP(addr); ip != nil {
		return ip.String()
	}
	return addr
}

// Key is the key a limit counts ip under: ip itself, or the /64 of an IPv6
// address.
func Key(ip string) string {
	parsed := net.ParseIP(ip)
	if parsed == nil || parsed.To4() != nil {
		return ip
	}
	return net.IP(parsed.To16()[:8]).String() + "/64"
}

// cgnat is the shared address space of RFC 6598, which carrier-grade NAT and
// overlay networks such as Tailscale use inside a network.
var cgnat = netip.MustParsePrefix("100.64.0.0/10")

// Shared reports whether ip, an address IP chose, may stand for many clients
// at once, so that a limit must not count it as one client: it is not a
// public unicast address but a loopback, private (RFC 1918, RFC 4193),
// link-local, shared (RFC 6598) or unspecified one, or not an address at
// all. A request comes from one when it reaches the node through a proxy on
// the same host or network that names no client the node may trust: a local
// proxy that sends no X-Forwarded-For, Docker's userland proxy, a load
// balancer inside a private network. No client on the internet can open a
// connection from one, so such a request cannot have chosen its address.
func Shared(ip string) bool {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return true
	}
	a = a.Unmap()
	return a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast() || a.IsUnspecified() || cgnat.Contains(a)
}

// Forwarded reports whether r carries a header that a proxy adds to name the
// client it forwards for: X-Forwarded-For, X-Real-IP or Forwarded.
func Forwarded(r *http.Request) bool {
	for _, h := range [...]string{"X-Forwarded-For", "X-Real-Ip", "Forwarded"} {
		if len(r.Header.Values(h)) > 0 {
			return true
		}
	}
	return false
}

// HasXFF reports whether r carries X-Forwarded-For, the only header IP
// reads: Forwarded can be true from X-Real-IP or Forwarded alone, naming a
// client that trust_proxy cannot use.
func HasXFF(r *http.Request) bool {
	return len(r.Header.Values("X-Forwarded-For")) > 0
}

func xForwardedForEntries(values []string) []string {
	var entries []string
	for _, value := range values {
		for _, entry := range strings.Split(value, ",") {
			if entry = strings.TrimSpace(entry); entry != "" {
				entries = append(entries, entry)
			}
		}
	}
	return entries
}

func parseForwardedIP(value string) net.IP {
	value = strings.TrimSpace(value)
	if ip := net.ParseIP(value); ip != nil {
		return ip
	}
	if host, _, err := net.SplitHostPort(value); err == nil {
		return net.ParseIP(host)
	}
	if strings.HasPrefix(value, "[") && strings.HasSuffix(value, "]") {
		return net.ParseIP(strings.TrimSuffix(strings.TrimPrefix(value, "["), "]"))
	}
	return nil
}
