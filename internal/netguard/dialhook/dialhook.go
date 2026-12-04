// Package dialhook is the leaf through which a package that netguard's own
// tests import (internal/p2p, through internal/headers) reaches netguard's
// Trusted dialer. Importing netguard from such a package would make an
// import cycle in netguard's and peerhygiene's tests, so the package asks
// this leaf for a dial instead, and netguard registers the real one when it
// is linked in. The node always links netguard; a binary or test that does
// not has no way to dial, so DialTrusted fails closed with ErrNoDialer
// rather than opening a connection netguard has not seen.
package dialhook

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync/atomic"
	"time"
)

// ErrNoDialer is returned by DialTrusted when netguard is not linked in.
var ErrNoDialer = errors.New("dialhook: netguard is not linked in, so no outbound dial is available")

// DialFunc dials address over network, within timeout, under netguard's
// Trusted rules.
type DialFunc func(ctx context.Context, network, address string, timeout time.Duration) (net.Conn, error)

var trusted atomic.Pointer[DialFunc]

// SetTrusted registers the Trusted dial. netguard calls it from init.
func SetTrusted(f DialFunc) { trusted.Store(&f) }

// DialTrusted dials an endpoint the operator configured, through netguard.
func DialTrusted(ctx context.Context, network, address string, timeout time.Duration) (net.Conn, error) {
	f := trusted.Load()
	if f == nil {
		return nil, ErrNoDialer
	}
	return (*f)(ctx, network, address, timeout)
}

// ClientFunc builds a Trusted HTTP client with the given overall timeout and
// response-header timeout (0 keeps the defaults).
type ClientFunc func(timeout time.Duration) *http.Client

var trustedClient atomic.Pointer[ClientFunc]

// SetTrustedClient registers the Trusted client factory. netguard calls it
// from init.
func SetTrustedClient(f ClientFunc) { trustedClient.Store(&f) }

// TrustedClient returns a netguard Trusted client for an operator-configured
// endpoint. Without netguard linked in, its transport refuses every request
// with ErrNoDialer.
func TrustedClient(timeout time.Duration) *http.Client {
	if f := trustedClient.Load(); f != nil {
		return (*f)(timeout)
	}
	return &http.Client{Timeout: timeout, Transport: noDialTransport{}}
}

type noDialTransport struct{}

func (noDialTransport) RoundTrip(*http.Request) (*http.Response, error) { return nil, ErrNoDialer }
