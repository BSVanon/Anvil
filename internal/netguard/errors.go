package netguard

import (
	"errors"
	"net"
	"time"

	"github.com/BSVanon/Anvil/internal/errclass"
)

// The classes ErrorClass reports. The set is fixed.
const (
	// ClassRefused: a Public client may not reach the destination.
	ClassRefused = errclass.ClassRefused
	// ClassOnionNeedsProxy: a .onion host with no proxy to carry it.
	ClassOnionNeedsProxy = errclass.ClassOnionNeedsProxy
	// ClassProxyUnreachable: the proxy is not configured, did not accept a
	// connection, or did not answer as SOCKS5.
	ClassProxyUnreachable = errclass.ClassProxyUnreachable
	// ClassTimeout: a dial, handshake or request ran out of time.
	ClassTimeout = errclass.ClassTimeout
	// ClassDNS: the name did not resolve to an address.
	ClassDNS = errclass.ClassDNS
	// ClassConnect: the connection could not be made, or broke; through a
	// proxy, the proxy could not reach the destination.
	ClassConnect = errclass.ClassConnect
	// ClassCanceled: the caller cancelled the request or dial.
	ClassCanceled = errclass.ClassCanceled
	// ClassTLS: the TLS handshake failed.
	ClassTLS = errclass.ClassTLS
	// ClassOther: anything else.
	ClassOther = errclass.ClassOther
)

// ErrorClass returns the class of err from a netguard Dialer, transport or
// client, or of an error that wraps one, such as an http.Client's
// *url.Error: refused, onion_needs_proxy, proxy_unreachable, timeout, dns,
// connect, tls or other. It returns "" for a nil err.
//
// Errors from Public Dialers, transports and clients carry a class and a
// fixed description only: never the destination's name, its address or the
// proxy's address. An http.Client still wraps them in a *url.Error that
// names the request's URL, which a user supplied, so callers log a Public
// failure by its class only. No netguard error of either kind names the
// proxy.
func ErrorClass(err error) string {
	return errclass.ErrorClass(err)
}

func classify(class, detail string, from error) error {
	return errclass.Wrap(class, detail, from)
}

// publicError returns err in a form that names no destination and no proxy.
func publicError(err error) error {
	if err == nil {
		return nil
	}
	if ce := errclass.Classified(err); ce != nil {
		return ce
	}
	var re *refusedError
	if errors.As(err, &re) {
		return re
	}
	if errors.Is(err, ErrOnionNeedsProxy) {
		return ErrOnionNeedsProxy
	}
	return classify(ErrorClass(err), "", err)
}

// scrubAddr is the address a scrubbed connection reports for its remote
// end, so nothing that logs RemoteAddr() names the destination or proxy.
type scrubAddr struct{}

func (scrubAddr) Network() string { return "tcp" }
func (scrubAddr) String() string  { return "redacted" }

// scrubConn is a connection whose I/O errors do not name either end: a
// Public connection's remote end is the destination, and a proxied one's is
// the proxy. Each *net.OpError keeps its operation and cause, so timeouts,
// io.EOF and net.ErrClosed read as before.
type scrubConn struct{ net.Conn }

func (c *scrubConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	return n, scrubIO(err)
}

func (c *scrubConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	return n, scrubIO(err)
}

// RemoteAddr reports a fixed placeholder: the real remote end is the
// destination (Public) or the proxy.
func (c *scrubConn) RemoteAddr() net.Addr { return scrubAddr{} }

func (c *scrubConn) Close() error { return scrubIO(c.Conn.Close()) }

func (c *scrubConn) SetDeadline(t time.Time) error { return scrubIO(c.Conn.SetDeadline(t)) }

func (c *scrubConn) SetReadDeadline(t time.Time) error { return scrubIO(c.Conn.SetReadDeadline(t)) }

func (c *scrubConn) SetWriteDeadline(t time.Time) error {
	return scrubIO(c.Conn.SetWriteDeadline(t))
}

func scrubIO(err error) error {
	var opErr *net.OpError
	if err == nil || !errors.As(err, &opErr) {
		return err
	}
	if opErr.Err == nil {
		return classify(ClassConnect, "the connection failed", err)
	}
	return &net.OpError{Op: opErr.Op, Net: opErr.Net, Err: opErr.Err}
}
