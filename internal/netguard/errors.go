package netguard

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"time"
)

// The classes ErrorClass reports. The set is fixed.
const (
	// ClassRefused: a Public client may not reach the destination.
	ClassRefused = "refused"
	// ClassOnionNeedsProxy: a .onion host with no proxy to carry it.
	ClassOnionNeedsProxy = "onion_needs_proxy"
	// ClassProxyUnreachable: the proxy is not configured, did not accept a
	// connection, or did not answer as SOCKS5.
	ClassProxyUnreachable = "proxy_unreachable"
	// ClassTimeout: a dial, handshake or request ran out of time.
	ClassTimeout = "timeout"
	// ClassDNS: the name did not resolve to an address.
	ClassDNS = "dns"
	// ClassConnect: the connection could not be made, or broke; through a
	// proxy, the proxy could not reach the destination.
	ClassConnect = "connect"
	// ClassCanceled: the caller cancelled the request or dial.
	ClassCanceled = "canceled"
	// ClassTLS: the TLS handshake failed.
	ClassTLS = "tls"
	// ClassOther: anything else.
	ClassOther = "other"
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
	if err == nil {
		return ""
	}
	var ce *classError
	switch {
	case errors.As(err, &ce):
		return ce.class
	case errors.Is(err, ErrRefused):
		return ClassRefused
	case errors.Is(err, ErrOnionNeedsProxy):
		return ClassOnionNeedsProxy
	case errors.Is(err, ErrProxyRequired), errors.Is(err, ErrProxyNotAnswering):
		return ClassProxyUnreachable
	case isTimeout(err):
		return ClassTimeout
	case errors.Is(err, context.Canceled):
		return ClassCanceled
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return ClassDNS
	}
	if isTLSError(err) {
		return ClassTLS
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return ClassConnect
	}
	return ClassOther
}

// classError is a failure described by its class and fixed text only.
type classError struct {
	class  string
	detail string // fixed text, never a value from the destination or the settings
	cause  error  // a sentinel errors.Is may find; its text is never included
	// timeout is what Timeout reports, so http and websocket code that
	// tests net.Error still sees a timeout.
	timeout bool
}

func (e *classError) Error() string {
	if e.detail == "" {
		return "netguard: " + e.class
	}
	return "netguard: " + e.class + ": " + e.detail
}

func (e *classError) Unwrap() error   { return e.cause }
func (e *classError) Timeout() bool   { return e.timeout }
func (e *classError) Temporary() bool { return e.timeout }

// safeSentinels are the only errors a classError keeps from what it
// replaces: their text names nothing.
var safeSentinels = []error{
	context.DeadlineExceeded, context.Canceled, os.ErrDeadlineExceeded,
	net.ErrClosed, io.EOF, io.ErrUnexpectedEOF, ErrProxyRequired, ErrProxyNotAnswering,
}

// classify replaces from with a classError of class, keeping only a safe
// sentinel and whether it was a timeout. A timeout is reported as one
// whatever class the caller expected.
func classify(class, detail string, from error) error {
	e := &classError{class: class, detail: detail, timeout: isTimeout(from)}
	if e.timeout {
		e.class = ClassTimeout
	}
	if !e.timeout && errors.Is(from, context.Canceled) {
		e.class = ClassCanceled
	}
	for _, s := range safeSentinels {
		if errors.Is(from, s) {
			e.cause = s
			break
		}
	}
	return e
}

// publicError returns err in a form that names no destination and no proxy.
func publicError(err error) error {
	if err == nil {
		return nil
	}
	var ce *classError
	if errors.As(err, &ce) {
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

func isTimeout(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func isTLSError(err error) bool {
	var (
		recordErr   tls.RecordHeaderError
		alertErr    tls.AlertError
		verifyErr   *tls.CertificateVerificationError
		authorityEr x509.UnknownAuthorityError
		hostnameErr x509.HostnameError
		invalidErr  x509.CertificateInvalidError
	)
	if errors.As(err, &recordErr) || errors.As(err, &alertErr) || errors.As(err, &verifyErr) ||
		errors.As(err, &authorityEr) || errors.As(err, &hostnameErr) || errors.As(err, &invalidErr) {
		return true
	}
	for e := err; e != nil; e = errors.Unwrap(e) {
		if msg := e.Error(); strings.HasPrefix(msg, "tls: ") || strings.HasPrefix(msg, "x509: ") {
			return true
		}
	}
	return false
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
