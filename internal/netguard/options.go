package netguard

import (
	"crypto/tls"
	"time"
)

// The defaults Options applies to a zero field.
const (
	// DefaultDialTimeout bounds one dial, including a proxy's handshake.
	DefaultDialTimeout = 30 * time.Second
	// DefaultTLSHandshakeTimeout bounds a TLS handshake, and the opening
	// handshake of a WebSocket.
	DefaultTLSHandshakeTimeout = 10 * time.Second
	// DefaultResponseHeaderTimeout bounds the wait for a response's headers
	// once the request is written.
	DefaultResponseHeaderTimeout = 30 * time.Second
	// DefaultPublicTimeout is a Public http.Client's whole-request timeout.
	DefaultPublicTimeout = 30 * time.Second
)

// Options tunes a Dialer, transport or client. Every field has a bounded
// default, so the zero value never lets a destination hold a connection
// forever:
//
//   - DialTimeout: DefaultDialTimeout (30s), for both kinds.
//   - TLSHandshakeTimeout: DefaultTLSHandshakeTimeout (10s), for both kinds.
//     DialTLSContext completes its handshake within DialTimeout plus this,
//     and DialWebsocket opens the WebSocket (dial, TLS and upgrade) within
//     DialTimeout plus this, whether or not ctx has a deadline.
//   - ResponseHeaderTimeout: DefaultResponseHeaderTimeout (30s), for both
//     kinds' transports and clients.
//   - Timeout: a Public client's is DefaultPublicTimeout (30s); a Trusted
//     client's is none, so streams (SSE, long poll) to configured endpoints
//     stay open. The handshake and header timeouts still apply to both.
//
// A caller overrides any of them with a positive value. Timeout and
// ResponseHeaderTimeout also take a negative value, meaning no limit; a
// negative DialTimeout or TLSHandshakeTimeout is the default.
type Options struct {
	// DialTimeout bounds one dial, including a proxy's handshake.
	DialTimeout time.Duration
	// TLSHandshakeTimeout bounds a TLS handshake and a WebSocket's opening
	// handshake.
	TLSHandshakeTimeout time.Duration
	// ResponseHeaderTimeout bounds the wait for response headers in
	// transports and clients. Dialers ignore it.
	ResponseHeaderTimeout time.Duration
	// Timeout is the http.Client's whole-request timeout. Transports and
	// Dialers ignore it.
	Timeout time.Duration
	// MaxResponseHeaderBytes bounds the response headers a transport reads.
	// Zero keeps net/http's default. Dialers ignore it.
	MaxResponseHeaderBytes int64
	// TLSConfig is cloned for TLS connections. Nil uses Go's defaults with
	// TLS 1.2 as the minimum.
	TLSConfig *tls.Config
}

func (o Options) dialTimeout() time.Duration {
	if o.DialTimeout > 0 {
		return o.DialTimeout
	}
	return DefaultDialTimeout
}

func (o Options) tlsHandshakeTimeout() time.Duration {
	if o.TLSHandshakeTimeout > 0 {
		return o.TLSHandshakeTimeout
	}
	return DefaultTLSHandshakeTimeout
}

// responseHeaderTimeout is the transport's value: zero means no limit.
func (o Options) responseHeaderTimeout() time.Duration {
	switch {
	case o.ResponseHeaderTimeout > 0:
		return o.ResponseHeaderTimeout
	case o.ResponseHeaderTimeout < 0:
		return 0
	}
	return DefaultResponseHeaderTimeout
}

// clientTimeout is the http.Client's value for kind: zero means no limit.
func (o Options) clientTimeout(kind Kind) time.Duration {
	switch {
	case o.Timeout > 0:
		return o.Timeout
	case o.Timeout < 0:
		return 0
	}
	if kind == Trusted {
		return 0
	}
	return DefaultPublicTimeout
}

// TimeoutOptions is Options for a client whose caller sets an operator
// timeout: t bounds the whole request and, since a header wait can never
// outlast it, the response-header wait too, so an operator-set timeout over
// the 30s default is honored. A t of zero or less is the zero Options.
func TimeoutOptions(t time.Duration) Options {
	if t <= 0 {
		return Options{}
	}
	return Options{Timeout: t, ResponseHeaderTimeout: t}
}
