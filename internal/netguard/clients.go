package netguard

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"strings"
	"time"

	"golang.org/x/net/websocket"
)

// Dialer dials TCP, TLS and WebSocket connections under one kind's rules.
// A Dialer from a Network uses that Network; one from the package-level
// constructors uses the process-wide Network at each dial. The zero Dialer
// is a Public Dialer with default Options on the process-wide Network.
type Dialer struct {
	kind    Kind
	opts    Options
	network *Network
	// exchange is set on an ExchangeDialer: Public rules, but the address
	// came from peer exchange and a WebSocket may be plaintext.
	exchange bool
}

func (d *Dialer) resolve() *Network {
	if d.network != nil {
		return d.network
	}
	return processNetwork()
}

func (d *Dialer) public() bool { return d.kind != Trusted }

// Kind returns the kind of client d dials for.
func (d *Dialer) Kind() Kind {
	if d.public() {
		return Public
	}
	return Trusted
}

// DialContext dials address ("host:port") over tcp, tcp4 or tcp6.
func (d *Dialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	if d.exchange {
		if err := checkExchangeAddress(address); err != nil {
			return nil, err
		}
	}
	conn, err := d.resolve().dial(ctx, d.Kind(), network, address, d.opts.dialTimeout(), d.exchange)
	if err != nil && d.public() {
		return nil, publicError(err)
	}
	return conn, err
}

// Dial is DialContext with a background context, for APIs that take a
// func(network, address string) (net.Conn, error).
func (d *Dialer) Dial(network, address string) (net.Conn, error) {
	return d.DialContext(context.Background(), network, address)
}

// DialTLSContext dials address and completes a TLS handshake, within
// Options' DialTimeout plus TLSHandshakeTimeout whether or not ctx has a
// deadline. The server name is address's host unless cfg (or
// Options.TLSConfig, when cfg is nil) sets one; it is never the address the
// connection reached.
func (d *Dialer) DialTLSContext(ctx context.Context, network, address string, cfg *tls.Config) (*tls.Conn, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return nil, errors.New("netguard: the address is not host:port")
	}
	if cfg == nil {
		cfg = d.opts.TLSConfig
	}
	conf := &tls.Config{MinVersion: tls.VersionTLS12}
	if cfg != nil {
		conf = cfg.Clone()
	}
	if conf.ServerName == "" {
		conf.ServerName = host
	}
	conn, err := d.DialContext(ctx, network, address)
	if err != nil {
		return nil, err
	}
	hsCtx, cancel := context.WithTimeout(ctx, d.opts.tlsHandshakeTimeout())
	defer cancel()
	tlsConn := tls.Client(conn, conf)
	if err := tlsConn.HandshakeContext(hsCtx); err != nil {
		_ = conn.Close()
		if d.public() {
			return nil, classify(ClassTLS, "the TLS handshake failed", err)
		}
		return nil, err
	}
	return tlsConn, nil
}

// DialWebsocket opens a WebSocket client connection for config, dialing
// through d, and completes the dial, any TLS handshake and the opening
// handshake within Options' DialTimeout plus TLSHandshakeTimeout whether
// or not ctx has a deadline. It is golang.org/x/net/websocket's
// Config.DialContext with the connection made here: config.Dialer is not
// used. For a Public dialer the location must pass CheckPublicURL (wss
// only).
func (d *Dialer) DialWebsocket(ctx context.Context, config *websocket.Config) (*websocket.Conn, error) {
	if config == nil || config.Location == nil {
		return nil, websocket.ErrBadWebSocketLocation
	}
	if config.Origin == nil {
		return nil, websocket.ErrBadWebSocketOrigin
	}
	loc := config.Location
	if d.exchange {
		if err := checkExchangeURL(loc); err != nil {
			return nil, err
		}
	} else if d.public() {
		if err := CheckPublicURL(loc); err != nil {
			return nil, err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, d.opts.dialTimeout()+d.opts.tlsHandshakeTimeout())
	defer cancel()
	port := loc.Port()
	var conn net.Conn
	var err error
	switch strings.ToLower(loc.Scheme) {
	case "ws":
		if port == "" {
			port = "80"
		}
		conn, err = d.DialContext(ctx, "tcp", net.JoinHostPort(loc.Hostname(), port))
	case "wss":
		if port == "" {
			port = "443"
		}
		cfg := config.TlsConfig
		if cfg == nil {
			cfg = d.opts.TLSConfig
		}
		conn, err = d.DialTLSContext(ctx, "tcp", net.JoinHostPort(loc.Hostname(), port), cfg)
	default:
		return nil, websocket.ErrBadScheme
	}
	if err != nil {
		return nil, err
	}
	// websocket.NewClient has no context: ctx's deadline, which is always
	// set here, bounds the handshake, and closing the connection on
	// cancellation ends it.
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	ws, err := websocket.NewClient(config, conn)
	stopped := stop()
	if err != nil || !stopped {
		_ = conn.Close()
		if err == nil {
			err = ctx.Err()
		}
		if d.public() {
			return nil, publicError(err)
		}
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return ws, nil
}

// Dialer returns a Dialer for kind that uses n.
func (n *Network) Dialer(kind Kind, opts Options) *Dialer {
	return &Dialer{kind: kind, opts: opts, network: n}
}

// TrustedDialer returns a Trusted Dialer on the process-wide Network: for
// raw TCP (BSV P2P), TLS and WebSocket (mesh) connections to endpoints the
// operator configured.
func TrustedDialer(opts Options) *Dialer { return &Dialer{kind: Trusted, opts: opts} }

// PublicDialer returns a Public Dialer on the process-wide Network: for raw
// TCP, TLS and WebSocket connections to user-supplied destinations.
func PublicDialer(opts Options) *Dialer { return &Dialer{kind: Public, opts: opts} }

// ExchangeDialer returns a Dialer on the process-wide Network for peers a
// remote node advertised (peer exchange), which no operator vetted. It is a
// Public dialer: a direct name is resolved once, every answer is checked, and
// only a checked address is dialed. In onion and all modes a name is instead
// sent unresolved to the proxy. IP literals always pass RefusedClass first.
// A WebSocket may be ws or wss, since mesh peers advertise their endpoint as
// given. Like every Public dialer its errors name no destination.
func ExchangeDialer(opts Options) *Dialer { return &Dialer{kind: Public, opts: opts, exchange: true} }

// newTransport returns an http.Transport that dials only through d, with
// d's handshake and response-header timeouts. It never uses an HTTP proxy
// from the environment: net.proxy is the one proxy setting. A transport
// built on the process-wide Network is tracked so Configure can close its
// idle connections.
func newTransport(d *Dialer) *http.Transport {
	t := &http.Transport{
		Proxy:                 nil,
		DialContext:           d.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   d.opts.tlsHandshakeTimeout(),
		ResponseHeaderTimeout: d.opts.responseHeaderTimeout(),
		ExpectContinueTimeout: time.Second,
		// Zero keeps net/http's default.
		MaxResponseHeaderBytes: d.opts.MaxResponseHeaderBytes,
	}
	if d.opts.TLSConfig != nil {
		t.TLSClientConfig = d.opts.TLSConfig.Clone()
	}
	if d.network == nil {
		trackLateBound(t)
	}
	return t
}

// Transport returns n's http.RoundTripper for kind. A Trusted one is an
// *http.Transport; a Public one checks every request's URL with
// CheckPublicURL before sending it, redirects included.
func (n *Network) Transport(kind Kind, opts Options) http.RoundTripper {
	return transportFor(n.Dialer(kind, opts))
}

func transportFor(d *Dialer) http.RoundTripper {
	t := newTransport(d)
	if d.public() {
		return &publicTransport{base: t}
	}
	return t
}

// Client returns an http.Client for kind on n, with Options' timeouts. A
// Public client also refuses a redirect to a URL CheckPublicURL refuses,
// and stops after 10.
func (n *Network) Client(kind Kind, opts Options) *http.Client {
	return clientFor(n.Dialer(kind, opts))
}

func clientFor(d *Dialer) *http.Client {
	c := &http.Client{Transport: transportFor(d), Timeout: d.opts.clientTimeout(d.Kind())}
	if d.public() {
		c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("netguard: stopped after 10 redirects")
			}
			if err := CheckPublicURL(req.URL); err != nil {
				return errors.Join(errors.New("netguard: redirect"), err)
			}
			return nil
		}
	}
	return c
}

// TrustedTransport returns an *http.Transport on the process-wide Network
// for endpoints the operator configured. A caller may tune its timeouts and
// pool fields, but must not replace DialContext or Proxy.
func TrustedTransport(opts Options) *http.Transport {
	return newTransport(TrustedDialer(opts))
}

// PublicTransport returns a Public http.RoundTripper on the process-wide
// Network, for user-supplied URLs.
func PublicTransport(opts Options) http.RoundTripper { return transportFor(PublicDialer(opts)) }

// TrustedClient returns an http.Client on the process-wide Network for
// endpoints the operator configured: broadcasters, providers, peers, the
// update source, and ACME (as acme.Client's HTTPClient).
func TrustedClient(opts Options) *http.Client {
	c := clientFor(TrustedDialer(opts))
	c.Transport = overridable{base: c.Transport}
	return c
}

// PublicClient returns an http.Client on the process-wide Network for
// user-supplied URLs: push endpoints, relay destinations, pull sources.
func PublicClient(opts Options) *http.Client { return clientFor(PublicDialer(opts)) }

// publicTransport refuses a request whose URL a Public client may not
// reach before the dial, so a refused scheme or host is refused on the
// first request and on every redirect hop, whatever CheckRedirect a caller
// installs. Its errors name no destination.
type publicTransport struct {
	base *http.Transport
}

func (t *publicTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if rt := testRoundTripper.Load(); rt != nil {
		return (*rt).RoundTrip(req)
	}
	if err := CheckPublicURL(req.URL); err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, publicError(err)
	}
	return resp, nil
}

// CloseIdleConnections lets http.Client.CloseIdleConnections reach the
// wrapped transport.
func (t *publicTransport) CloseIdleConnections() { t.base.CloseIdleConnections() }
