package netguard

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// ErrNotLoopback is returned by the loopback helpers for a destination that
// is not this host's loopback address.
var ErrNotLoopback = errors.New("netguard: not a loopback address")

// ErrNotLocal is returned when LocalTransport is asked to reach an address
// outside loopback, private and link-local space.
var ErrNotLocal = errors.New("netguard: not a local address")

// IsLoopbackHost reports whether host is localhost or a loopback IP
// literal (127.0.0.0/8, ::1, or the IPv4-mapped form).
func IsLoopbackHost(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(strings.Trim(host, "[]")), ".")
	if host == "localhost" {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.Zone() == "" && addr.Unmap().IsLoopback()
}

// LoopbackDialer dials this host's own loopback addresses and nothing
// else. It is for the admin CLIs and doctor probes that call the node's own
// port: that traffic never leaves the machine, so net.proxy never carries
// it, and a proxy that cannot reach this host must not break `anvil info`.
// A destination that is not loopback is refused, so the helper cannot
// become a way around the proxy. "localhost" is dialed as 127.0.0.1 with
// no DNS lookup.
func LoopbackDialer(timeout time.Duration) func(ctx context.Context, network, address string) (net.Conn, error) {
	if timeout <= 0 {
		timeout = DefaultDialTimeout
	}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		switch network {
		case "tcp", "tcp4", "tcp6":
		default:
			return nil, errors.New("netguard: only tcp is dialed")
		}
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, errors.New("netguard: the address is not host:port")
		}
		if !IsLoopbackHost(host) {
			return nil, ErrNotLoopback
		}
		if strings.EqualFold(strings.TrimSuffix(host, "."), "localhost") {
			host = "127.0.0.1"
		}
		d := &net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}
		return d.DialContext(ctx, network, net.JoinHostPort(host, port))
	}
}

// verifiedDialer runs verify on each connection dial opens and closes the
// connection when verify refuses it. A nil verify returns dial unchanged.
func verifiedDialer(dial func(ctx context.Context, network, address string) (net.Conn, error), verify func(net.Conn) error) func(ctx context.Context, network, address string) (net.Conn, error) {
	if verify == nil {
		return dial
	}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		if err := verify(conn); err != nil {
			_ = conn.Close()
			return nil, err
		}
		return conn, nil
	}
}

// LoopbackTransport returns an http.Transport that reaches loopback
// addresses only, with Options' handshake and response-header timeouts. A
// redirect to another host fails at the dial.
func LoopbackTransport(opts Options) *http.Transport {
	return LoopbackTransportVerified(opts, nil)
}

// LoopbackTransportVerified is LoopbackTransport that runs verify on every
// connection it opens, before any byte is written. A non-nil error closes the
// connection and fails the dial. A nil verify checks nothing.
func LoopbackTransportVerified(opts Options, verify func(net.Conn) error) *http.Transport {
	t := &http.Transport{
		Proxy:                 nil,
		DialContext:           verifiedDialer(LoopbackDialer(opts.dialTimeout()), verify),
		MaxIdleConns:          10,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   opts.tlsHandshakeTimeout(),
		ResponseHeaderTimeout: opts.responseHeaderTimeout(),
	}
	if opts.TLSConfig != nil {
		t.TLSClientConfig = opts.TLSConfig.Clone()
	}
	return t
}

// LoopbackClient returns an http.Client on LoopbackTransport, with
// Options.Timeout as its whole-request timeout (none when zero).
func LoopbackClient(opts Options) *http.Client {
	return LoopbackClientVerified(opts, nil)
}

// LoopbackClientVerified is LoopbackClient on LoopbackTransportVerified.
func LoopbackClientVerified(opts Options, verify func(net.Conn) error) *http.Client {
	timeout := opts.Timeout
	if timeout < 0 {
		timeout = 0
	}
	return &http.Client{Transport: overridable{base: LoopbackTransportVerified(opts, verify)}, Timeout: timeout}
}

// localSocketControl permits only loopback, private and link-local socket
// addresses. It is the last check after a name has resolved.
func localSocketControl(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return ErrNotLocal
	}
	class, refused := RefusedClass(ap.Addr())
	if refused && (class == "loopback" || class == "private" || class == "link-local") {
		return nil
	}
	return ErrNotLocal
}

// LocalDialer reaches the node's own listen address directly, never through
// net.proxy. The resolved socket must be loopback, private or link-local, so
// this helper cannot become a direct path to the public internet.
func LocalDialer(timeout time.Duration) func(ctx context.Context, network, address string) (net.Conn, error) {
	if timeout <= 0 {
		timeout = DefaultDialTimeout
	}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		switch network {
		case "tcp", "tcp4", "tcp6":
		default:
			return nil, errors.New("netguard: only tcp is dialed")
		}
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, errors.New("netguard: the address is not host:port")
		}
		if strings.EqualFold(strings.TrimSuffix(host, "."), "localhost") {
			host = "127.0.0.1"
			address = net.JoinHostPort(host, port)
		}
		d := &net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second, Control: localSocketControl}
		return d.DialContext(ctx, network, address)
	}
}

// LocalTransport returns an http.Transport for the node's own listen
// address. It dials loopback, private or link-local sockets directly and
// refuses every other address. It is for CLI checks that call the address
// the node listens on.
func LocalTransport(opts Options) *http.Transport {
	return LocalTransportVerified(opts, nil)
}

// LocalTransportVerified is LocalTransport that runs verify on every
// connection it opens, before any byte is written, as LoopbackTransportVerified
// does.
func LocalTransportVerified(opts Options, verify func(net.Conn) error) *http.Transport {
	t := &http.Transport{
		Proxy:                 nil,
		DialContext:           verifiedDialer(LocalDialer(opts.dialTimeout()), verify),
		MaxIdleConns:          10,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   opts.tlsHandshakeTimeout(),
		ResponseHeaderTimeout: opts.responseHeaderTimeout(),
	}
	if opts.TLSConfig != nil {
		t.TLSClientConfig = opts.TLSConfig.Clone()
	}
	return t
}

// ClientForURL returns LoopbackClient when raw's host is loopback and
// TrustedClient otherwise, for probes whose target is configured and may be
// the node's own address or a remote endpoint. Raw that does not parse
// gets the Trusted client, whose requests then fail on the URL.
func ClientForURL(raw string, opts Options) *http.Client {
	if u, err := url.Parse(raw); err == nil && IsLoopbackHost(u.Hostname()) {
		return LoopbackClient(opts)
	}
	return TrustedClient(opts)
}
