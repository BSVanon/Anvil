package netguard

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BSVanon/Anvil/internal/errclass"
	"github.com/BSVanon/Anvil/internal/netguard/dialhook"
	"github.com/BSVanon/Anvil/internal/netguard/proxyconf"
	"golang.org/x/net/proxy"
)

// Kind says whose destination a connection reaches. The zero Kind is
// Public, and any value other than Trusted is treated as Public, so a
// Dialer or call that does not set a kind fails closed.
type Kind int

const (
	// Public connections reach destinations a user supplied: push
	// endpoints, relay destinations, pull sources. They reach public
	// addresses only (see RefusedClass and checkPublicHost), a direct dial
	// goes to the address that was checked, their HTTP clients accept
	// https and wss only, and their errors name no destination (see
	// ErrorClass).
	Public Kind = iota
	// Trusted connections reach endpoints the operator configured: peers,
	// seeds, broadcasters, providers, the update source, ACME. Any address
	// is allowed, so peers on the operator's own network keep working.
	Trusted
)

func (k Kind) String() string {
	if k == Trusted {
		return "trusted"
	}
	return "public"
}

// ErrProxyRequired is returned for a dial that must use the proxy when
// none is configured. Settings validation refuses mode all without a
// proxy, so this is a backstop.
var ErrProxyRequired = errclass.ErrProxyRequired

// Resolver looks up a host's addresses. *net.Resolver satisfies it.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

type dialFunc func(ctx context.Context, network, address string) (net.Conn, error)

// Network is the one outbound network layer. Every outbound connection the
// node makes is meant to go through it: it routes each dial direct or
// through the configured SOCKS5 proxy by net.proxy_mode, and holds a Public
// client to public addresses.
//
// Routing, for both kinds:
//   - mode off: every dial is direct, and a .onion host is refused;
//   - mode onion: a .onion host goes through the proxy, the rest direct; a
//     .onion host with no proxy is refused;
//   - mode all: every dial goes through the proxy. Nothing falls back to a
//     direct dial, so a proxy that is down fails every dial.
//
// Through the proxy the host name is passed as given (socks5h) and never
// resolved locally. A Public dial still refuses a literal non-public
// address, a malformed name, localhost and numeric names first. A direct
// Public dial resolves the name once, refuses it if any address it resolves
// to is refused, and dials the addresses it checked, so DNS rebinding
// cannot swap them.
type Network struct {
	settings proxyconf.Settings
	resolver Resolver
	// direct dials a connection with no proxy. Nil uses a net.Dialer.
	direct func(kind Kind, timeout time.Duration) dialFunc
	// toProxy connects to the proxy itself. Nil uses a net.Dialer.
	toProxy dialFunc
}

// New returns a Network for the raw [net] settings. It validates them as
// config load does.
func New(proxyURL, mode string) (*Network, error) {
	s, err := proxyconf.Parse(proxyURL, mode)
	if err != nil {
		return nil, err
	}
	return &Network{settings: s, resolver: net.DefaultResolver}, nil
}

var current atomic.Pointer[Network]

var offNetwork = &Network{settings: proxyconf.Settings{Mode: proxyconf.Off}, resolver: net.DefaultResolver}

// ErrConfiguredAfterDial is returned by Configure for a settings change
// after the process-wide Network has dialed.
var ErrConfiguredAfterDial = errors.New("netguard: the net settings cannot change after the first outbound connection")

// configMu orders the first dial against Configure: a dial marks the
// process-wide Network used and reads it under the read lock, and Configure
// checks the mark and stores under the write lock, so no connection is made
// under settings that Configure then replaces.
var (
	configMu           sync.RWMutex
	dialedOnProcessNet atomic.Bool
)

// Configure sets the process-wide Network from the raw [net] settings. The
// node calls it once per entry point, before its first outbound connection.
// Dialers, transports and clients built by the package-level constructors
// read the process-wide Network at each dial, so one built before Configure
// follows it too, and Configure closes the idle pooled connections of
// every transport they built.
//
// Once any such Dialer has dialed, Configure refuses settings that differ
// from the ones in force, with ErrConfiguredAfterDial, so no connection made
// under the old settings can outlive a change; the same settings are
// accepted. Until Configure succeeds the process-wide Network is mode off
// with no proxy.
func Configure(proxyURL, mode string) error {
	n, err := New(proxyURL, mode)
	if err != nil {
		return err
	}
	return setProcessNetwork(n)
}

// ConfigureUnusableProxy sets the process-wide Network to mode, onion or all,
// with no usable proxy: the node asked for proxying and the proxy it named
// cannot be used. A connection that must use the proxy is refused with
// ErrProxyRequired (a .onion host with ErrOnionNeedsProxy) and none is dialed
// direct. Mode off has nothing to refuse, so it is the same as Configure with
// no proxy.
func ConfigureUnusableProxy(mode string) error {
	m, err := proxyconf.ParseMode(mode)
	if err != nil {
		return err
	}
	return setProcessNetwork(&Network{settings: proxyconf.Settings{Mode: m}, resolver: net.DefaultResolver})
}

func setProcessNetwork(n *Network) error {
	configMu.Lock()
	if dialedOnProcessNet.Load() && n.settings != Default().settings {
		configMu.Unlock()
		return ErrConfiguredAfterDial
	}
	current.Store(n)
	configMu.Unlock()
	closeLateBoundIdle()
	return nil
}

// processNetwork marks the process-wide Network used and returns it.
func processNetwork() *Network {
	configMu.RLock()
	defer configMu.RUnlock()
	dialedOnProcessNet.Store(true)
	return Default()
}

// Default returns the process-wide Network.
func Default() *Network {
	if n := current.Load(); n != nil {
		return n
	}
	return offNetwork
}

// Settings returns the validated settings n applies.
func (n *Network) Settings() proxyconf.Settings { return n.settings }

// viaProxy reports whether a dial to host goes through the proxy.
func (n *Network) viaProxy(host string) (bool, error) {
	onion := IsOnion(host)
	switch n.settings.Mode {
	case proxyconf.All:
		if n.settings.Proxy == "" {
			return false, ErrProxyRequired
		}
		return true, nil
	case proxyconf.Onion:
		if onion {
			if n.settings.Proxy == "" {
				return false, ErrOnionNeedsProxy
			}
			return true, nil
		}
	}
	if onion {
		return false, ErrOnionNeedsProxy
	}
	return false, nil
}

// dial connects to address over TCP under kind's rules. A connection that
// is Public or goes through the proxy reports I/O errors that name neither
// end (see scrubConn).
func (n *Network) dial(ctx context.Context, kind Kind, network, address string, timeout time.Duration, exchange bool) (net.Conn, error) {
	switch network {
	case "tcp", "tcp4", "tcp6":
	default:
		return nil, errors.New("netguard: only tcp is dialed")
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, errors.New("netguard: the address is not host:port")
	}
	if p, err := strconv.Atoi(port); err != nil || p < 1 || p > 65535 {
		return nil, errors.New("netguard: the port is not 1-65535")
	}
	trusted := kind == Trusted
	if !trusted {
		if err := checkPublicHost(host); err != nil {
			return nil, err
		}
	}
	proxied := false
	if _, literalErr := netip.ParseAddr(host); exchange && literalErr != nil && n.settings.Mode != proxyconf.Off {
		if n.settings.Proxy == "" {
			return nil, ErrProxyRequired
		}
		proxied = true
	} else {
		proxied, err = n.viaProxy(host)
		if err != nil {
			return nil, err
		}
	}
	if timeout <= 0 {
		timeout = DefaultDialTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var conn net.Conn
	switch {
	case proxied:
		conn, err = n.dialProxy(ctx, net.JoinHostPort(host, port), timeout)
	case trusted:
		return n.directDialer(Trusted, timeout)(ctx, network, address)
	default:
		conn, err = n.dialPublicDirect(ctx, network, host, port, timeout)
	}
	if err != nil {
		return nil, err
	}
	return &scrubConn{Conn: conn}, nil
}

func (n *Network) directDialer(kind Kind, timeout time.Duration) dialFunc {
	if n.direct != nil {
		return n.direct(kind, timeout)
	}
	d := &net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}
	if kind != Trusted {
		d.Control = publicSocketControl
	}
	return d.DialContext
}

// dialProxy connects to target through the SOCKS5 proxy. The target's host
// is sent to the proxy as given; a name is resolved there, never here. Its
// errors carry a class only, because the SOCKS5 library's errors name both
// the proxy and the target.
func (n *Network) dialProxy(ctx context.Context, target string, timeout time.Duration) (net.Conn, error) {
	forward := n.toProxy
	if forward == nil {
		forward = (&net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}).DialContext
	}
	var reached atomic.Bool
	toProxy := func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := forward(ctx, network, address)
		reached.Store(err == nil)
		return conn, err
	}
	socks, err := proxy.SOCKS5("tcp", n.settings.Proxy, nil, contextDialer(toProxy))
	if err != nil {
		return nil, classify(ClassProxyUnreachable, "the proxy setting cannot be used", err)
	}
	cd, ok := socks.(proxy.ContextDialer)
	if !ok {
		return nil, classify(ClassOther, "the SOCKS5 dialer takes no context", nil)
	}
	conn, err := cd.DialContext(ctx, "tcp", target)
	if err != nil {
		if !reached.Load() {
			return nil, classify(ClassProxyUnreachable, "the proxy did not accept a connection", err)
		}
		return nil, classify(ClassConnect, "the proxy did not connect to the destination", err)
	}
	return conn, nil
}

// dialPublicDirect resolves host once, refuses it if any address is
// refused, and dials the checked addresses in turn, each within its share
// of the time left.
func (n *Network) dialPublicDirect(ctx context.Context, network, host, port string, timeout time.Duration) (net.Conn, error) {
	addrs, err := n.resolvePublic(ctx, network, host)
	if err != nil {
		return nil, err
	}
	dial := n.directDialer(Public, timeout)
	var firstErr error
	for i, addr := range addrs {
		attempt, cancel := partialDeadline(ctx, len(addrs)-i)
		conn, err := dial(attempt, network, net.JoinHostPort(addr.String(), port))
		cancel()
		if err == nil {
			return conn, nil
		}
		if firstErr == nil {
			firstErr = err
		}
		if ctx.Err() != nil {
			break
		}
	}
	var re *refusedError
	if errors.As(firstErr, &re) {
		return nil, re // the socket check refused it
	}
	return nil, classify(ClassConnect, "the destination did not accept a connection", firstErr)
}

// partialDeadline gives one of the remaining addresses its share of the
// time ctx has left, as net.Dialer does for a name with several addresses:
// an equal share, but at least two seconds while that much is left, so an
// address that never answers cannot use the time the next one needs.
func partialDeadline(ctx context.Context, remaining int) (context.Context, context.CancelFunc) {
	deadline, ok := ctx.Deadline()
	if !ok || remaining <= 1 {
		return context.WithCancel(ctx)
	}
	left := time.Until(deadline)
	share := left / time.Duration(remaining)
	const saneMinimum = 2 * time.Second
	if share < saneMinimum {
		share = min(saneMinimum, left)
	}
	return context.WithTimeout(ctx, share)
}

func (n *Network) resolvePublic(ctx context.Context, network, host string) ([]netip.Addr, error) {
	if addr, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{addr.Unmap()}, nil // checkPublicHost already judged it
	}
	family := "ip"
	switch network {
	case "tcp4":
		family = "ip4"
	case "tcp6":
		family = "ip6"
	}
	resolver := n.resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	found, err := resolver.LookupNetIP(ctx, family, host)
	if err != nil {
		// The resolver's error names the host, which a user supplied.
		return nil, classify(ClassDNS, "the name did not resolve", err)
	}
	if len(found) == 0 {
		return nil, classify(ClassDNS, "the name resolved to no address", nil)
	}
	addrs := make([]netip.Addr, 0, len(found))
	for _, addr := range found {
		if class, bad := RefusedClass(addr); bad {
			return nil, refused("name resolves to a " + class + " address")
		}
		addrs = append(addrs, addr.Unmap())
	}
	return addrs, nil
}

type contextDialer dialFunc

func (d contextDialer) Dial(network, address string) (net.Conn, error) {
	return d(context.Background(), network, address)
}

func (d contextDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return d(ctx, network, address)
}

func init() {
	dialhook.SetTrusted(func(ctx context.Context, network, address string, timeout time.Duration) (net.Conn, error) {
		return TrustedDialer(Options{DialTimeout: timeout}).DialContext(ctx, network, address)
	})
	dialhook.SetTrustedClient(func(timeout time.Duration) *http.Client {
		return TrustedClient(TimeoutOptions(timeout))
	})
}
