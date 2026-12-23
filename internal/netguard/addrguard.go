package netguard

import (
	"errors"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
)

// ErrRefused is wrapped by every refusal of a Public client's destination:
// a non-public address, a name that is not a public hostname, a refused
// scheme, or a redirect to any of those. Its messages name the class
// refused, never the destination, so a caller that logs the error does not
// log a user-supplied address.
var ErrRefused = errors.New("netguard: refused destination")

// ErrOnionNeedsProxy is returned for a .onion host when no proxy carries it:
// net.proxy_mode is off, or it is onion with no net.proxy set.
var ErrOnionNeedsProxy = errors.New("netguard: a .onion host needs net.proxy with net.proxy_mode onion or all")

// refusedError is a refusal: it names the class refused, never the
// destination, and errors.Is finds ErrRefused in it.
type refusedError struct{ class string }

func (e *refusedError) Error() string        { return ErrRefused.Error() + ": " + e.class }
func (e *refusedError) Is(target error) bool { return target == ErrRefused }

func refused(class string) error { return &refusedError{class: class} }

type refusedRange struct {
	prefix netip.Prefix
	class  string
}

// refusedV4 are the IPv4 ranges a Public client never dials. Each is
// unreachable from the public internet or reaches this host or its own
// network.
var refusedV4 = []refusedRange{
	{netip.MustParsePrefix("0.0.0.0/8"), "unspecified"},
	{netip.MustParsePrefix("10.0.0.0/8"), "private"},
	{netip.MustParsePrefix("100.64.0.0/10"), "cgnat"},
	{netip.MustParsePrefix("127.0.0.0/8"), "loopback"},
	{netip.MustParsePrefix("169.254.0.0/16"), "link-local"},
	{netip.MustParsePrefix("172.16.0.0/12"), "private"},
	{netip.MustParsePrefix("192.0.0.0/24"), "ietf-protocol"}, // includes 192.0.0.170 and .171, NAT64 discovery
	{netip.MustParsePrefix("192.0.2.0/24"), "documentation"},
	{netip.MustParsePrefix("192.88.99.0/24"), "6to4-relay"},
	{netip.MustParsePrefix("192.168.0.0/16"), "private"},
	{netip.MustParsePrefix("198.18.0.0/15"), "benchmarking"},
	{netip.MustParsePrefix("198.51.100.0/24"), "documentation"},
	{netip.MustParsePrefix("203.0.113.0/24"), "documentation"},
	{netip.MustParsePrefix("224.0.0.0/4"), "multicast"},
	{netip.MustParsePrefix("240.0.0.0/4"), "reserved"}, // includes 255.255.255.255
}

// refusedV6 are the IPv6 ranges refused outright. IPv4-mapped addresses are
// unmapped and judged as IPv4 before this table is consulted, and the
// translation prefixes in embeddedV4 are judged by the address they carry.
var refusedV6 = []refusedRange{
	{netip.MustParsePrefix("::/96"), "ipv4-compatible"}, // includes :: and ::1, matched first below
	{netip.MustParsePrefix("::ffff:0:0:0/96"), "ipv4-translated"},
	{netip.MustParsePrefix("64:ff9b:1::/48"), "nat64-local"},
	{netip.MustParsePrefix("100::/64"), "discard"},
	{netip.MustParsePrefix("100:0:0:1::/64"), "discard"}, // dummy IPv6 prefix, RFC 9780
	{netip.MustParsePrefix("2001::/32"), "teredo"},
	{netip.MustParsePrefix("2001:2::/48"), "benchmarking"},
	{netip.MustParsePrefix("2001:db8::/32"), "documentation"},
	{netip.MustParsePrefix("3fff::/20"), "documentation"},
	{netip.MustParsePrefix("5f00::/16"), "reserved"}, // SRv6 segment identifiers
	{netip.MustParsePrefix("fc00::/7"), "ula"},
	{netip.MustParsePrefix("fe80::/10"), "link-local"},
	{netip.MustParsePrefix("fec0::/10"), "site-local"},
	{netip.MustParsePrefix("ff00::/8"), "multicast"},
}

var (
	nat64Prefix  = netip.MustParsePrefix("64:ff9b::/96")
	sixToFourNet = netip.MustParsePrefix("2002::/16")
)

// RefusedClass reports whether a Public client refuses addr, and the class
// it falls in: unspecified, loopback, private, cgnat, link-local, ula,
// site-local, multicast, reserved, ietf-protocol, documentation,
// benchmarking, 6to4-relay, ipv4-compatible, ipv4-translated, nat64-local,
// discard or teredo. An IPv4-mapped address (::ffff:a.b.c.d) is judged as
// the IPv4 address it maps, and so are the NAT64 (64:ff9b::/96) and 6to4
// (2002::/16) forms, which carry one. The SIIT form (::ffff:0:a.b.c.d) and
// Teredo (2001::/32) are refused outright. An address with a zone is
// refused as link-local.
func RefusedClass(addr netip.Addr) (string, bool) {
	if !addr.IsValid() {
		return "invalid", true
	}
	if addr.Zone() != "" {
		return "link-local", true
	}
	addr = addr.Unmap()
	if addr.Is4() {
		for _, r := range refusedV4 {
			if r.prefix.Contains(addr) {
				return r.class, true
			}
		}
		return "", false
	}
	switch {
	case addr.IsUnspecified():
		return "unspecified", true
	case addr.IsLoopback():
		return "loopback", true
	case nat64Prefix.Contains(addr):
		b := addr.As16()
		return RefusedClass(netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]}))
	case sixToFourNet.Contains(addr):
		b := addr.As16()
		return RefusedClass(netip.AddrFrom4([4]byte{b[2], b[3], b[4], b[5]}))
	}
	for _, r := range refusedV6 {
		if r.prefix.Contains(addr) {
			return r.class, true
		}
	}
	return "", false
}

// normalizeHost lower-cases host and drops one trailing dot.
func normalizeHost(host string) string {
	return strings.TrimSuffix(strings.ToLower(host), ".")
}

// IsOnion reports whether host is a Tor onion service name.
func IsOnion(host string) bool {
	h := normalizeHost(host)
	return len(h) > len(".onion") && strings.HasSuffix(h, ".onion")
}

// checkPublicHost refuses, for a Public client, a host that is a literal
// non-public address, a name that is not a hostname (see hostnameSyntaxOK),
// localhost or a name under .localhost, or a name whose last label is
// numeric. A numeric last label is never a public hostname, and some
// resolvers and proxies read forms such as "127.1" or "0x7f.1" as an IPv4
// address. A hostname that passes is still resolved and every address
// checked before a direct dial; with a proxy it is resolved there.
func checkPublicHost(host string) error {
	if host == "" {
		return refused("empty host")
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if class, bad := RefusedClass(addr); bad {
			return refused(class)
		}
		return nil
	}
	if !hostnameSyntaxOK(host) {
		return refused("hostname syntax")
	}
	h := normalizeHost(host)
	if h == "" || h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return refused("localhost")
	}
	last := h[strings.LastIndex(h, ".")+1:]
	if numericLabel(last) {
		return refused("numeric name")
	}
	if localOnlyName(h) {
		return refused("local name")
	}
	return nil
}

// localOnlySuffixes are the suffixes that name hosts on a local network only:
// reserved (local, internal, home.arpa) or set aside by the naming authorities
// and in common use for private networks. Nothing under them is a public host.
var localOnlySuffixes = []string{
	".local", ".localdomain", ".internal", ".home.arpa", ".lan", ".home", ".intranet", ".corp", ".private",
}

// localOnlyName reports whether the normalized host h can only name a host on
// a local network: a single label (no dot), or a name under localOnlySuffixes.
// A direct dial resolves the name and refuses a private answer, but through a
// proxy the name is resolved at the proxy, whose network this node cannot see,
// so a name that can only be local is refused before the proxy sees it.
func localOnlyName(h string) bool {
	if !strings.Contains(h, ".") {
		return true
	}
	for _, suffix := range localOnlySuffixes {
		if strings.HasSuffix(h, suffix) {
			return true
		}
	}
	return false
}

// hostnameSyntaxOK reports whether host is an ASCII hostname: at most 253
// characters after one optional trailing dot, made of labels of 1 to 63
// letters, digits and hyphens that neither start nor end with a hyphen. An
// internationalized name passes in its xn-- form only. A '%', whitespace,
// a control character, a non-ASCII character or an empty label (as in
// "a..b" or "a.b..") fails.
func hostnameSyntaxOK(host string) bool {
	h := strings.TrimSuffix(host, ".")
	if h == "" || len(h) > 253 {
		return false
	}
	for _, label := range strings.Split(h, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

func numericLabel(label string) bool {
	if strings.HasPrefix(label, "0x") {
		label = label[2:]
		if label == "" {
			return true
		}
		for _, c := range label {
			if !strings.ContainsRune("0123456789abcdef", c) {
				return false
			}
		}
		return true
	}
	if label == "" {
		return false
	}
	for _, c := range label {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// CheckPublicURL applies a Public client's static checks to u: its scheme
// is https or wss, it carries no credentials, and its host passes the
// address and hostname checks. It does not resolve the name; the dial does
// that. Callers that take a URL from a user can call it to refuse the URL
// when it is given, not only when it is used.
func CheckPublicURL(u *url.URL) error {
	if u == nil {
		return refused("empty URL")
	}
	switch strings.ToLower(u.Scheme) {
	case "https", "wss":
	case "http", "ws":
		return refused("plaintext scheme")
	default:
		return refused("scheme")
	}
	if u.User != nil {
		return refused("credentials in URL")
	}
	return checkPublicHost(u.Hostname())
}

// publicSocketControl is the last check before a Public client's direct
// socket connects: the address the kernel is asked to connect to must be
// one RefusedClass accepts. The dial already checked the address it chose;
// this holds the rule at the socket for any path that reaches it.
func publicSocketControl(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		host, _, splitErr := net.SplitHostPort(address)
		if splitErr != nil {
			return refused("unparsable socket address")
		}
		addr, parseErr := netip.ParseAddr(host)
		if parseErr != nil {
			return refused("socket address is not an IP")
		}
		ap = netip.AddrPortFrom(addr, 0)
	}
	if class, bad := RefusedClass(ap.Addr()); bad {
		return refused(class)
	}
	return nil
}

// checkExchangeAddress is ExchangeDialer's static rule for a "host:port".
// IP literals must pass RefusedClass; names must have safe public-hostname
// syntax. The Network later resolves a direct name once and checks every
// answer, or sends it unresolved to the proxy.
func checkExchangeAddress(address string) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return refused("address syntax")
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return checkPublicHost(host)
	}
	if class, bad := RefusedClass(addr); bad {
		return refused(class)
	}
	return nil
}

// checkExchangeURL is checkExchangeAddress for a ws or wss URL.
func checkExchangeURL(u *url.URL) error {
	if u == nil {
		return refused("empty URL")
	}
	switch strings.ToLower(u.Scheme) {
	case "ws", "wss":
	default:
		return refused("scheme")
	}
	if u.User != nil {
		return refused("credentials in URL")
	}
	return checkExchangeAddress(net.JoinHostPort(u.Hostname(), "1"))
}
