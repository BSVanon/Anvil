// Package errclass maps errors to fixed diagnostic values.
package errclass

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"io/fs"
	"net"
	"os"
	"strings"
	"syscall"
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
	// ClassDiskFull means the filesystem is out of space or quota.
	ClassDiskFull = "disk_full"
	// ClassPermission means the operation lacks filesystem permission.
	ClassPermission = "permission"
	// ClassNotFound means the filesystem entry does not exist.
	ClassNotFound = "not_found"
	// ClassReadOnly means the filesystem is read-only.
	ClassReadOnly = "read_only"
	// ClassOther: anything else.
	ClassOther = "other"
)

// Sentinels shared with netguard so wrapping preserves errors.Is.
var (
	ErrRefused           = errors.New("netguard: refused destination")
	ErrOnionNeedsProxy   = errors.New("netguard: a .onion host needs net.proxy with net.proxy_mode onion or all")
	ErrProxyRequired     = errors.New("netguard: net.proxy_mode needs net.proxy")
	ErrProxyNotAnswering = errors.New("netguard: the proxy does not answer as SOCKS5")
)

// FixedClass carries a class and a diagnostic that are both fixed strings.
type FixedClass struct {
	Class, Message string
}

func (e *FixedClass) Error() string      { return e.Message }
func (e *FixedClass) ErrorClass() string { return e.Class }

// ErrorClass returns a fixed class for err, or an empty string for nil.
func ErrorClass(err error) string {
	if err == nil {
		return ""
	}
	var ce *classError
	var named interface{ ErrorClass() string }
	switch {
	case errors.As(err, &ce):
		return ce.class
	case errors.As(err, &named):
		return named.ErrorClass()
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
	switch {
	case errors.Is(err, syscall.ENOSPC), errors.Is(err, syscall.EDQUOT):
		return ClassDiskFull
	case errors.Is(err, fs.ErrPermission):
		return ClassPermission
	case errors.Is(err, fs.ErrNotExist):
		return ClassNotFound
	case errors.Is(err, syscall.EROFS):
		return ClassReadOnly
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

// Wrap replaces from with a classError of class, keeping only a safe
// sentinel and whether it was a timeout. A timeout is reported as one
// whatever class the caller expected.
func Wrap(class, detail string, from error) error {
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

// Classified returns the wrapped fixed-text error, if present.
func Classified(err error) error {
	var ce *classError
	if errors.As(err, &ce) {
		return ce
	}
	return nil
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
